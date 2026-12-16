//go:build linux && !android && (amd64 || arm64)

package media

import "sync"

// NativeRenderer renders a frame of video into an OpenGL framebuffer object on
// the active GL thread.
type NativeRenderer func(glCtx uintptr, fb uint32, w, h int) bool

// GLDisplayKind identifies the native display handle passed to libmpv for
// zero-copy hardware decoding interop.
type GLDisplayKind int32

const (
	GLDisplayNone GLDisplayKind = iota
	GLDisplayWayland
	GLDisplayX11
)

var (
	nativeMu        sync.RWMutex
	nativeRenderers = map[uintptr]NativeRenderer{}

	glHostMu     sync.RWMutex
	glProcFn     func(name string) uintptr
	glDisplayFn  func() (GLDisplayKind, uintptr)
	glRunOnMain  func(fn func())
	glTasksMu    sync.Mutex
	glTasksQueue []func()
)

// RegisterNativeRenderer registers a callback invoked by the GL renderer when
// updating a surface whose Native field equals id.
func RegisterNativeRenderer(id uintptr, fn NativeRenderer) {
	if id == 0 || fn == nil {
		return
	}
	nativeMu.Lock()
	nativeRenderers[id] = fn
	nativeMu.Unlock()
}

// UnregisterNativeRenderer removes a previously registered native renderer.
func UnregisterNativeRenderer(id uintptr) {
	if id == 0 {
		return
	}
	nativeMu.Lock()
	delete(nativeRenderers, id)
	nativeMu.Unlock()
}

// RenderNative invokes the registered renderer for id into fb (w×h) on glCtx.
func RenderNative(id, glCtx uintptr, fb uint32, w, h int) bool {
	nativeMu.RLock()
	fn := nativeRenderers[id]
	nativeMu.RUnlock()
	if fn == nil {
		return false
	}
	return fn(glCtx, fb, w, h)
}

// RegisterGLHost registers the Linux GL host callbacks implemented by
// internal/gpu/gl.
func RegisterGLHost(proc func(name string) uintptr, display func() (GLDisplayKind, uintptr), runOnMain func(fn func())) {
	glHostMu.Lock()
	glProcFn = proc
	glDisplayFn = display
	glRunOnMain = runOnMain
	glHostMu.Unlock()
}

// GLProcAddress resolves an OpenGL symbol pointer for the current context.
func GLProcAddress(name string) uintptr {
	glHostMu.RLock()
	fn := glProcFn
	glHostMu.RUnlock()
	if fn == nil {
		return 0
	}
	return fn(name)
}

// GLDisplay returns the native Wayland or X11 display handle when available.
func GLDisplay() (GLDisplayKind, uintptr) {
	glHostMu.RLock()
	fn := glDisplayFn
	glHostMu.RUnlock()
	if fn == nil {
		return GLDisplayNone, 0
	}
	return fn()
}

// RunOnGL schedules fn to run on the GTK/OpenGL main thread with an active GL
// context.
func RunOnGL(fn func()) {
	if fn == nil {
		return
	}
	glHostMu.RLock()
	run := glRunOnMain
	glHostMu.RUnlock()
	if run == nil {
		EnqueueGLTask(fn)
		return
	}
	run(fn)
}

// EnqueueGLTask queues fn to run on the next GL Render pass when no context
// is ready yet.
func EnqueueGLTask(fn func()) {
	if fn == nil {
		return
	}
	glTasksMu.Lock()
	glTasksQueue = append(glTasksQueue, fn)
	glTasksMu.Unlock()
}

// DrainGLTasks runs all queued GL tasks in the currently bound OpenGL context.
func DrainGLTasks() {
	glTasksMu.Lock()
	if len(glTasksQueue) == 0 {
		glTasksMu.Unlock()
		return
	}
	tasks := glTasksQueue
	glTasksQueue = nil
	glTasksMu.Unlock()
	for _, fn := range tasks {
		fn()
	}
}
