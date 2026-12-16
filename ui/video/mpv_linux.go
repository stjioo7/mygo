//go:build linux && !android && (amd64 || arm64)

package video

import (
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"

	"github.com/egoist/mygo/internal/media"
	"github.com/egoist/mygo/internal/scene"
)

// On Linux with OpenGL enabled, libmpv decodes video (with VA-API / NVDEC
// hardware decoding where available) and renders frames directly into an
// OpenGL framebuffer texture via mpv_render_context, avoiding CPU pixel copies
// and GStreamer VA-API/HLS playback stalls. When libmpv is unavailable or
// MYGO_GPU=0 / MYGO_VIDEO_BACKEND=gst is set, newEngine falls back to
// GStreamer (newGSTEngine).

var (
	mpvOnce sync.Once
	mpvErr  error

	cSetLocale func(category int32, locale string) uintptr
	localeMu   sync.Mutex

	mpvCreate                        func() uintptr
	mpvInitialize                    func(ctx uintptr) int32
	mpvTerminateDestroy              func(ctx uintptr)
	mpvSetOptionString               func(ctx uintptr, name, data string) int32
	mpvSetProperty                   func(ctx uintptr, name string, format int32, data unsafe.Pointer) int32
	mpvSetPropertyString             func(ctx uintptr, name, data string) int32
	mpvCommand                       func(ctx uintptr, args **byte) int32
	mpvObserveProperty               func(ctx uintptr, userdata uint64, name string, format int32) int32
	mpvWaitEvent                     func(ctx uintptr, timeout float64) uintptr
	mpvWakeup                        func(ctx uintptr)
	mpvErrorString                   func(err int32) uintptr
	mpvRequestLogMessages            func(ctx uintptr, minLevel string) int32
	mpvRenderContextCreate           func(res *uintptr, mpv uintptr, params unsafe.Pointer) int32
	mpvRenderContextSetUpdateCb      func(ctx uintptr, cb, cbCtx uintptr)
	mpvRenderContextUpdate           func(ctx uintptr) uint64
	mpvRenderContextRender           func(ctx uintptr, params unsafe.Pointer) int32
	mpvRenderContextReportSwap       func(ctx uintptr)
	mpvRenderContextFree             func(ctx uintptr)

	cbMPVGetProcAddress uintptr
	cbMPVUpdate         uintptr

	mpvNextID  atomic.Uintptr
	mpvEngines sync.Map // uintptr -> *mpvEngine
)

const (
	mpvFormatNone   = 0
	mpvFormatString = 1
	mpvFormatFlag   = 3
	mpvFormatInt64  = 4
	mpvFormatDouble = 5

	mpvEventNone            = 0
	mpvEventShutdown        = 1
	mpvEventLogMessage      = 2
	mpvEventEndFile         = 7
	mpvEventFileLoaded      = 8
	mpvEventVideoReconfig   = 17
	mpvEventPlaybackRestart = 21
	mpvEventPropertyChange  = 22

	mpvEndReasonEOF   = 0
	mpvEndReasonError = 4

	mpvRenderParamInvalid           = 0
	mpvRenderParamAPIType           = 1
	mpvRenderParamOpenGLInitParams  = 2
	mpvRenderParamOpenGLFBO         = 3
	mpvRenderParamFlipY             = 4
	mpvRenderParamX11Display        = 8
	mpvRenderParamWLDisplay         = 9
	mpvRenderParamBlockForTarget    = 12
	mpvRenderUpdateFrame            = 1

	glRGBA8Internal = 0x8058
)

type mpvRenderParam struct {
	typ  int32
	_    int32
	data unsafe.Pointer
}

type mpvOpenGLInitParams struct {
	getProcAddress    uintptr
	getProcAddressCtx uintptr
}

type mpvOpenGLFBO struct {
	fbo            int32
	w, h           int32
	internalFormat int32
}

type mpvEvent struct {
	eventID       int32
	err           int32
	replyUserdata uint64
	data          uintptr
}

type mpvEventProperty struct {
	name   uintptr
	format int32
	_      int32
	data   uintptr
}

type mpvEventEndFileData struct {
	reason int32
	err    int32
}

type mpvEventLogMessageData struct {
	prefix uintptr
	level  uintptr
	text   uintptr
	logLvl int32
}

func loadMPV() error {
	mpvOnce.Do(func() {
		lib, err := purego.Dlopen("libmpv.so.2", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			lib, err = purego.Dlopen("libmpv.so", purego.RTLD_NOW|purego.RTLD_GLOBAL)
			if err != nil {
				mpvErr = fmt.Errorf("%w: %v", ErrUnsupported, err)
				return
			}
		}
		defer func() {
			if v := recover(); v != nil {
				mpvErr = fmt.Errorf("%w: %v", ErrUnsupported, v)
			}
		}()
		purego.RegisterLibFunc(&mpvCreate, lib, "mpv_create")
		purego.RegisterLibFunc(&mpvInitialize, lib, "mpv_initialize")
		purego.RegisterLibFunc(&mpvTerminateDestroy, lib, "mpv_terminate_destroy")
		purego.RegisterLibFunc(&mpvSetOptionString, lib, "mpv_set_option_string")
		purego.RegisterLibFunc(&mpvSetProperty, lib, "mpv_set_property")
		purego.RegisterLibFunc(&mpvSetPropertyString, lib, "mpv_set_property_string")
		purego.RegisterLibFunc(&mpvCommand, lib, "mpv_command")
		purego.RegisterLibFunc(&mpvObserveProperty, lib, "mpv_observe_property")
		purego.RegisterLibFunc(&mpvWaitEvent, lib, "mpv_wait_event")
		purego.RegisterLibFunc(&mpvWakeup, lib, "mpv_wakeup")
		purego.RegisterLibFunc(&mpvErrorString, lib, "mpv_error_string")
		purego.RegisterLibFunc(&mpvRequestLogMessages, lib, "mpv_request_log_messages")
		purego.RegisterLibFunc(&mpvRenderContextCreate, lib, "mpv_render_context_create")
		purego.RegisterLibFunc(&mpvRenderContextSetUpdateCb, lib, "mpv_render_context_set_update_callback")
		purego.RegisterLibFunc(&mpvRenderContextUpdate, lib, "mpv_render_context_update")
		purego.RegisterLibFunc(&mpvRenderContextRender, lib, "mpv_render_context_render")
		purego.RegisterLibFunc(&mpvRenderContextReportSwap, lib, "mpv_render_context_report_swap")
		purego.RegisterLibFunc(&mpvRenderContextFree, lib, "mpv_render_context_free")

		if sym, err := purego.Dlsym(purego.RTLD_DEFAULT, "setlocale"); err == nil && sym != 0 {
			purego.RegisterFunc(&cSetLocale, sym)
		}
		if cSetLocale != nil {
			cSetLocale(1 /* LC_NUMERIC */, "C")
		}

		cbMPVGetProcAddress = purego.NewCallback(func(_ uintptr, namePtr uintptr) uintptr {
			if namePtr == 0 {
				return 0
			}
			return media.GLProcAddress(goString((*byte)(cptr(namePtr))))
		})
		cbMPVUpdate = purego.NewCallback(func(cbCtx uintptr) {
			if v, ok := mpvEngines.Load(cbCtx); ok {
				v.(*mpvEngine).onUpdate()
			}
		})
	})
	return mpvErr
}

func newEngine(s source) (media.Engine, error) {
	if os.Getenv("MYGO_VIDEO_BACKEND") == "gst" || os.Getenv("MYGO_GPU") == "0" {
		return newGSTEngine(s)
	}
	if err := loadMPV(); err != nil {
		return newGSTEngine(s)
	}
	return newMPVEngine(s)
}

type mpvEngine struct {
	id     uintptr
	h      uintptr
	memfd  int
	uri    string
	done   sync.WaitGroup
	closed atomic.Bool
	dirty  atomic.Bool

	renderMu sync.Mutex
	rctx     uintptr
	rctxCtx  uintptr

	mu         sync.Mutex
	wake       func()
	w, hPx     int
	state      media.State
	err        error
	buffering  bool
	fileLoaded bool
	hasFrame   bool
	sentFirst  bool
	ended      bool
	wantPlay   bool
	loop       bool
	rate       float64
	volume     float64
	muted      bool
	lastPosNs   int64
	durationNs  int64
	seeking     bool
	seekTo      time.Duration
	pendingSeek *time.Duration
}

func newMPVEngine(s source) (media.Engine, error) {
	id := mpvNextID.Add(1)
	e := &mpvEngine{
		id:     id,
		memfd:  -1,
		state:  media.Loading,
		rate:   1,
		volume: 1,
	}
	uri := s.url
	if s.data != nil {
		fd, err := memfd(s.data)
		if err != nil {
			return nil, err
		}
		e.memfd = fd
		uri = fmt.Sprintf("file:///proc/%d/fd/%d", os.Getpid(), fd)
	}
	e.uri = uri

	localeMu.Lock()
	if cSetLocale != nil {
		cSetLocale(1 /* LC_NUMERIC */, "C")
	}
	h := mpvCreate()
	localeMu.Unlock()
	if h == 0 {
		e.cleanupFD()
		return nil, errors.New("video: mpv_create failed")
	}
	e.h = h

	hwdec := strings.TrimSpace(os.Getenv("MYGO_MPV_HWDEC"))
	if hwdec == "" {
		hwdec = "auto-safe"
	}
	for _, opt := range [][2]string{
		{"vo", "libmpv"},
		{"hwdec", hwdec},
		{"keep-open", "yes"},
		{"idle", "yes"},
		{"osc", "no"},
		{"osd-level", "0"},
		{"input-default-bindings", "no"},
		{"input-vo-keyboard", "no"},
		{"video-timing-offset", "0"},
		{"audio-client-name", "MyDouyin"},
		{"pause", "yes"},
		{"cache", "yes"},
	} {
		mpvSetOptionString(h, opt[0], opt[1])
	}
	if os.Getenv("MYDOUYIN_VIDEO_DIAG") != "" {
		mpvRequestLogMessages(h, "info")
	}
	if rc := mpvInitialize(h); rc < 0 {
		mpvTerminateDestroy(h)
		e.cleanupFD()
		return nil, fmt.Errorf("video: mpv_initialize failed: %s", mpvErrText(rc))
	}

	mpvObserveProperty(h, 1, "width", mpvFormatInt64)
	mpvObserveProperty(h, 2, "height", mpvFormatInt64)
	mpvObserveProperty(h, 3, "paused-for-cache", mpvFormatFlag)
	mpvObserveProperty(h, 4, "eof-reached", mpvFormatFlag)
	mpvObserveProperty(h, 5, "duration", mpvFormatDouble)
	mpvObserveProperty(h, 6, "time-pos", mpvFormatDouble)

	mpvEngines.Store(id, e)
	media.RegisterNativeRenderer(id, e.renderFBO)

	e.done.Add(1)
	go e.events()

	// Create the libmpv OpenGL render context on the GL thread before
	// loading the URI so mpv never tries to initialize a standalone VO.
	media.RunOnGL(func() {
		if e.closed.Load() {
			return
		}
		if err := e.initRenderContextOnGL(0); err != nil {
			e.mu.Lock()
			e.state, e.err = media.Failed, err
			wake := e.wake
			e.mu.Unlock()
			if wake != nil {
				wake()
			}
			return
		}
		e.loadFile(e.uri)
	})
	return e, nil
}

func (e *mpvEngine) initRenderContextOnGL(glCtx uintptr) error {
	e.renderMu.Lock()
	defer e.renderMu.Unlock()
	return e.initRenderContextLocked(glCtx)
}

func (e *mpvEngine) initRenderContextLocked(glCtx uintptr) error {
	if e.rctx != 0 || e.closed.Load() {
		return nil
	}
	apiType := []byte("opengl\x00")
	initParams := mpvOpenGLInitParams{getProcAddress: cbMPVGetProcAddress}

	params := make([]mpvRenderParam, 0, 4)
	params = append(params,
		mpvRenderParam{typ: mpvRenderParamAPIType, data: unsafe.Pointer(&apiType[0])},
		mpvRenderParam{typ: mpvRenderParamOpenGLInitParams, data: unsafe.Pointer(&initParams)},
	)
	if kind, dpy := media.GLDisplay(); dpy != 0 {
		switch kind {
		case media.GLDisplayWayland:
			params = append(params, mpvRenderParam{typ: mpvRenderParamWLDisplay, data: cptr(dpy)})
		case media.GLDisplayX11:
			params = append(params, mpvRenderParam{typ: mpvRenderParamX11Display, data: cptr(dpy)})
		}
	}
	params = append(params, mpvRenderParam{typ: mpvRenderParamInvalid})

	var rctx uintptr
	rc := mpvRenderContextCreate(&rctx, e.h, unsafe.Pointer(&params[0]))
	runtime.KeepAlive(apiType)
	runtime.KeepAlive(initParams)
	runtime.KeepAlive(params)
	if rc < 0 || rctx == 0 {
		return fmt.Errorf("video: mpv_render_context_create failed: %s", mpvErrText(rc))
	}
	e.rctx = rctx
	e.rctxCtx = glCtx
	mpvRenderContextSetUpdateCb(rctx, cbMPVUpdate, e.id)
	return nil
}

func (e *mpvEngine) loadFile(uri string) {
	if e.closed.Load() || uri == "" {
		return
	}
	mpvCmd(e.h, "loadfile", uri, "replace")
}

func (e *mpvEngine) onUpdate() {
	if e.closed.Load() {
		return
	}
	e.dirty.Store(true)
	e.mu.Lock()
	if e.fileLoaded && e.w > 0 && e.hPx > 0 && !e.hasFrame {
		e.hasFrame = true
		if e.state == media.Loading {
			e.updateStateLocked()
		}
	}
	wake := e.wake
	e.mu.Unlock()
	if wake != nil {
		wake()
	}
}

func (e *mpvEngine) renderFBO(glCtx uintptr, fb uint32, w, h int) bool {
	if e.closed.Load() || fb == 0 || w <= 0 || h <= 0 {
		return false
	}
	e.renderMu.Lock()
	if e.rctx != 0 && e.rctxCtx == 0 && glCtx != 0 {
		e.rctxCtx = glCtx
	}
	if e.rctx != 0 && glCtx != 0 && e.rctxCtx != glCtx {
		// GTK recreated the GdkGLContext (e.g. when WebKit overlay realized
		// the GtkGLArea again): rebuild the mpv render context on the new one.
		mpvRenderContextFree(e.rctx)
		e.rctx, e.rctxCtx = 0, 0
		if err := e.initRenderContextLocked(glCtx); err != nil {
			e.renderMu.Unlock()
			return false
		}
	}
	rctx := e.rctx
	if rctx == 0 {
		e.renderMu.Unlock()
		return false
	}
	_ = mpvRenderContextUpdate(rctx)
	fbo := mpvOpenGLFBO{
		fbo:            int32(fb),
		w:              int32(w),
		h:              int32(h),
		internalFormat: glRGBA8Internal,
	}
	flipY := int32(0)
	block := int32(0)
	params := [4]mpvRenderParam{
		{typ: mpvRenderParamOpenGLFBO, data: unsafe.Pointer(&fbo)},
		{typ: mpvRenderParamFlipY, data: unsafe.Pointer(&flipY)},
		{typ: mpvRenderParamBlockForTarget, data: unsafe.Pointer(&block)},
		{typ: mpvRenderParamInvalid},
	}
	rc := mpvRenderContextRender(rctx, unsafe.Pointer(&params[0]))
	runtime.KeepAlive(fbo)
	runtime.KeepAlive(flipY)
	runtime.KeepAlive(block)
	runtime.KeepAlive(params)
	mpvRenderContextReportSwap(rctx)
	e.renderMu.Unlock()
	return rc >= 0
}

func (e *mpvEngine) events() {
	defer e.done.Done()
	for !e.closed.Load() {
		evPtr := mpvWaitEvent(e.h, 0.05)
		if evPtr == 0 {
			continue
		}
		ev := (*mpvEvent)(cptr(evPtr))
		switch ev.eventID {
		case mpvEventNone:
			continue
		case mpvEventShutdown:
			return
		case mpvEventLogMessage:
			if ev.data != 0 {
				lm := (*mpvEventLogMessageData)(cptr(ev.data))
				prefix := goString((*byte)(cptr(lm.prefix)))
				text := strings.TrimSpace(goString((*byte)(cptr(lm.text))))
				if text != "" {
					log.Printf("mpv[%s]: %s", prefix, text)
				}
			}
		case mpvEventFileLoaded:
			e.mu.Lock()
			e.fileLoaded = true
			pending := e.pendingSeek
			e.pendingSeek = nil
			if e.w > 0 && e.hPx > 0 && e.dirty.Load() {
				e.hasFrame = true
			}
			e.updateStateLocked()
			wake := e.wake
			e.mu.Unlock()
			if pending != nil {
				mpvCmd(e.h, "seek", fmt.Sprintf("%.6f", pending.Seconds()), "absolute")
			}
			if wake != nil {
				wake()
			}
		case mpvEventVideoReconfig:
			e.mu.Lock()
			if e.fileLoaded && e.w > 0 && e.hPx > 0 && !e.hasFrame {
				e.hasFrame = true
				e.updateStateLocked()
			}
			wake := e.wake
			e.mu.Unlock()
			if wake != nil {
				wake()
			}
		case mpvEventPlaybackRestart:
			e.mu.Lock()
			e.seeking = false
			if e.fileLoaded && e.w > 0 && e.hPx > 0 && !e.hasFrame {
				e.hasFrame = true
			}
			e.updateStateLocked()
			wake := e.wake
			e.mu.Unlock()
			if wake != nil {
				wake()
			}
		case mpvEventEndFile:
			if ev.data != 0 {
				ef := (*mpvEventEndFileData)(cptr(ev.data))
				e.mu.Lock()
				switch ef.reason {
				case mpvEndReasonError:
					e.state = media.Failed
					e.err = errors.New("video: " + mpvErrText(ef.err))
				case mpvEndReasonEOF:
					if !e.loop {
						e.ended = true
						e.state = media.Ended
					}
				}
				wake := e.wake
				e.mu.Unlock()
				if wake != nil {
					wake()
				}
			}
		case mpvEventPropertyChange:
			if ev.data != 0 {
				p := (*mpvEventProperty)(cptr(ev.data))
				e.handleProperty(ev.replyUserdata, p)
			}
		}
	}
}

func (e *mpvEngine) handleProperty(id uint64, p *mpvEventProperty) {
	if p.data == 0 || p.format == mpvFormatNone {
		return
	}
	e.mu.Lock()
	needWake := false
	switch id {
	case 1: // width
		if p.format == mpvFormatInt64 {
			e.w = int(*(*int64)(cptr(p.data)))
			if e.fileLoaded && e.w > 0 && e.hPx > 0 && e.dirty.Load() {
				e.hasFrame = true
				e.updateStateLocked()
				needWake = true
			}
		}
	case 2: // height
		if p.format == mpvFormatInt64 {
			e.hPx = int(*(*int64)(cptr(p.data)))
			if e.fileLoaded && e.w > 0 && e.hPx > 0 && e.dirty.Load() {
				e.hasFrame = true
				e.updateStateLocked()
				needWake = true
			}
		}
	case 3: // paused-for-cache
		if p.format == mpvFormatFlag {
			b := *(*int32)(cptr(p.data)) != 0
			if e.buffering != b {
				e.buffering = b
				e.updateStateLocked()
				needWake = true
			}
		}
	case 4: // eof-reached
		if p.format == mpvFormatFlag {
			eof := *(*int32)(cptr(p.data)) != 0
			if eof && !e.loop && !e.ended {
				e.ended = true
				e.updateStateLocked()
				needWake = true
			} else if !eof && e.ended {
				e.ended = false
				e.updateStateLocked()
				needWake = true
			}
		}
	case 5: // duration
		if p.format == mpvFormatDouble {
			d := *(*float64)(cptr(p.data))
			if d > 0 {
				e.durationNs = int64(d * float64(time.Second))
			}
		}
	case 6: // time-pos
		if p.format == mpvFormatDouble {
			pos := *(*float64)(cptr(p.data))
			if pos >= 0 {
				e.lastPosNs = int64(pos * float64(time.Second))
			}
		}
	}
	wake := e.wake
	e.mu.Unlock()
	if needWake && wake != nil {
		wake()
	}
}

func (e *mpvEngine) updateStateLocked() {
	if e.state == media.Failed {
		return
	}
	switch {
	case e.ended:
		e.state = media.Ended
	case !e.hasFrame:
		e.state = media.Loading
	case e.buffering:
		e.state = media.Buffering
	default:
		e.state = media.Ready
	}
}

func (e *mpvEngine) SetWake(wake func()) {
	e.mu.Lock()
	e.wake = wake
	e.mu.Unlock()
}

func (e *mpvEngine) Frame(time.Time) (media.Picture, bool, bool) {
	e.mu.Lock()
	w, h, ready := e.w, e.hPx, e.hasFrame
	if !ready || w <= 0 || h <= 0 {
		e.mu.Unlock()
		return media.Picture{}, false, false
	}
	changed := e.dirty.Swap(false) || !e.sentFirst
	e.sentFirst = true
	e.mu.Unlock()
	s := &scene.Surface{
		Format:   scene.SurfaceBGRA,
		Native:   e.id,
		NativeID: uint64(e.id),
	}
	return media.Picture{Surface: s, W: w, H: h}, changed, true
}

func (e *mpvEngine) Interval() time.Duration { return 0 }

func (e *mpvEngine) State() (media.State, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state, e.err
}

func (e *mpvEngine) Size() (int, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.w, e.hPx
}

func (e *mpvEngine) Duration() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	return time.Duration(max(e.durationNs, 0))
}

func (e *mpvEngine) Position() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.seeking {
		return e.seekTo
	}
	return time.Duration(max(e.lastPosNs, 0))
}

func (e *mpvEngine) Play() {
	if e.closed.Load() {
		return
	}
	e.mu.Lock()
	e.wantPlay = true
	ended := e.ended
	if ended {
		e.ended = false
		e.updateStateLocked()
	}
	e.mu.Unlock()
	if ended {
		e.Seek(0)
	}
	flag := int32(0)
	mpvSetProperty(e.h, "pause", mpvFormatFlag, unsafe.Pointer(&flag))
}

func (e *mpvEngine) Pause() {
	if e.closed.Load() {
		return
	}
	e.mu.Lock()
	e.wantPlay = false
	e.mu.Unlock()
	flag := int32(1)
	mpvSetProperty(e.h, "pause", mpvFormatFlag, unsafe.Pointer(&flag))
}

func (e *mpvEngine) Seek(d time.Duration) {
	if e.closed.Load() {
		return
	}
	d = max(d, 0)
	e.mu.Lock()
	e.ended = false
	e.seeking = true
	e.seekTo = d
	e.lastPosNs = int64(d)
	loaded := e.fileLoaded
	if !loaded {
		dc := d
		e.pendingSeek = &dc
	}
	e.updateStateLocked()
	e.mu.Unlock()
	if loaded {
		mpvCmd(e.h, "seek", fmt.Sprintf("%.6f", d.Seconds()), "absolute")
	}
}

func (e *mpvEngine) SetLoop(loop bool) {
	if e.closed.Load() {
		return
	}
	e.mu.Lock()
	e.loop = loop
	e.mu.Unlock()
	val := "no"
	if loop {
		val = "inf"
	}
	mpvSetPropertyString(e.h, "loop-file", val)
}

func (e *mpvEngine) SetRate(r float64) {
	if e.closed.Load() || r <= 0 {
		return
	}
	e.mu.Lock()
	e.rate = r
	e.mu.Unlock()
	mpvSetProperty(e.h, "speed", mpvFormatDouble, unsafe.Pointer(&r))
}

func (e *mpvEngine) SetVolume(v float64) {
	if e.closed.Load() {
		return
	}
	e.mu.Lock()
	e.volume = v
	e.mu.Unlock()
	vol := v * 100
	mpvSetProperty(e.h, "volume", mpvFormatDouble, unsafe.Pointer(&vol))
}

func (e *mpvEngine) SetMuted(m bool) {
	if e.closed.Load() {
		return
	}
	e.mu.Lock()
	e.muted = m
	e.mu.Unlock()
	flag := int32(0)
	if m {
		flag = 1
	}
	mpvSetProperty(e.h, "mute", mpvFormatFlag, unsafe.Pointer(&flag))
}

func (e *mpvEngine) Close() error {
	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	e.SetWake(nil)
	media.UnregisterNativeRenderer(e.id)
	mpvEngines.Delete(e.id)

	if e.h != 0 {
		mpvWakeup(e.h)
	}
	e.done.Wait()

	e.renderMu.Lock()
	hasRCtx := e.rctx != 0
	e.renderMu.Unlock()
	if hasRCtx {
		freed := make(chan struct{})
		media.RunOnGL(func() {
			e.renderMu.Lock()
			if e.rctx != 0 {
				mpvRenderContextFree(e.rctx)
				e.rctx = 0
			}
			e.renderMu.Unlock()
			close(freed)
		})
		select {
		case <-freed:
		case <-time.After(500 * time.Millisecond):
		}
	}

	if e.h != 0 {
		mpvTerminateDestroy(e.h)
		e.h = 0
	}
	e.cleanupFD()
	return nil
}

func (e *mpvEngine) cleanupFD() {
	if e.memfd >= 0 {
		syscall.Close(e.memfd)
		e.memfd = -1
	}
}

func mpvCmd(h uintptr, args ...string) int32 {
	if h == 0 || len(args) == 0 {
		return -1
	}
	bufs := make([][]byte, len(args))
	ptrs := make([]*byte, len(args)+1)
	for i, a := range args {
		bufs[i] = append([]byte(a), 0)
		ptrs[i] = &bufs[i][0]
	}
	rc := mpvCommand(h, &ptrs[0])
	runtime.KeepAlive(bufs)
	runtime.KeepAlive(ptrs)
	return rc
}

func mpvErrText(code int32) string {
	if mpvErrorString == nil {
		return fmt.Sprintf("mpv error %d", code)
	}
	p := mpvErrorString(code)
	if p == 0 {
		return fmt.Sprintf("mpv error %d", code)
	}
	return goString((*byte)(cptr(p)))
}
