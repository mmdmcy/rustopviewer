//go:build linux

package main

// A Wayland host: one output of a wlroots-style compositor (Hyprland,
// sway, river, ...) read through ext-image-copy-capture-v1 or, where the
// compositor lacks it, wlr-screencopy-unstable-v1, into shared-memory
// buffers; the mouse through zwlr_virtual_pointer_v1 and the keyboard
// through zwp_virtual_keyboard_v1 with a keymap of our own (wlkeymap.go);
// the clipboard through a data-control protocol (wlclipboard.go). All of
// it on one connection, spoken directly (wlwire.go).

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Wayland pixel formats (wl_shm.format) a capture can turn into BGRX.
const (
	shmARGB8888 = 0
	shmXRGB8888 = 1
	shmABGR8888 = 0x34324241
	shmXBGR8888 = 0x34324258
)

// Linux input event codes for the mouse buttons.
const (
	btnLeft   = 0x110
	btnRight  = 0x111
	btnMiddle = 0x112
)

// captureWait is how long Capture waits for the compositor's next frame;
// a compositor may hold a capture until the picture changes, so a still
// screen returns the last frame after this.
const captureWait = time.Second

// wlOutput is one monitor as wl_output describes it.
type wlOutput struct {
	id, global    uint32
	name, desc    string
	x, y          int32
	width, height int32 // the current mode, in pixels
	done          bool
}

var _ MultiMonitor = (*Wayland)(nil)

// Wayland is a host on a Wayland compositor. Its methods are safe to call
// from several goroutines.
type Wayland struct {
	c       *wlConn
	socket  string
	reg     uint32
	globals map[string]wlGlobal
	shm     uint32
	seat    uint32
	outputs []*wlOutput

	extMgr    uint32
	extSrcMgr uint32
	wlrMgr    uint32
	wlrVer    uint32

	captureMu sync.Mutex // serializes Capture and SelectMonitor

	inputMu    sync.Mutex // guards out, output metadata, capture, method, pointer, keyboard
	out        *wlOutput
	capture    capturer
	method     string // the capture protocol in use
	pointerMgr uint32
	pointerVer uint32
	pointer    uint32
	keyboard   *virtualKeyboard
	start      time.Time
}

// capturer reads one output into BGRX pixels.
type capturer interface {
	capture() (pixels []byte, width, height int, err error)
	size() (int, int)
	close()
}

// DialWayland connects to the compositor at a socket path and prepares
// capture and input for one output (by name; "" picks one, see
// pickOutput).
func DialWayland(socket, output string) (*Wayland, error) {
	c, err := dialWayland(socket)
	if err != nil {
		return nil, fmt.Errorf("connect to the Wayland compositor at %s: %w", socket, err)
	}
	w := &Wayland{c: c, socket: socket, start: time.Now()}
	if err := w.setup(output); err != nil {
		c.Close()
		return nil, err
	}
	return w, nil
}

func (w *Wayland) setup(output string) error {
	reg, globals, err := w.c.registry()
	if err != nil {
		return err
	}
	w.reg = reg
	w.globals = map[string]wlGlobal{}
	for _, g := range globals {
		if g.iface == "wl_output" {
			o := &wlOutput{global: g.name}
			if o.id, _, err = w.c.bind(reg, g, 4, w.outputEvents(o)); err != nil {
				return err
			}
			w.outputs = append(w.outputs, o)
			continue
		}
		if _, seen := w.globals[g.iface]; !seen {
			w.globals[g.iface] = g
		}
	}
	shm, ok := w.globals["wl_shm"]
	if !ok {
		return errors.New("the compositor offers no wl_shm (shared memory)")
	}
	if w.shm, _, err = w.c.bind(reg, shm, 1, nil); err != nil {
		return err
	}
	if seat, ok := w.globals["wl_seat"]; ok {
		if w.seat, _, err = w.c.bind(reg, seat, 1, nil); err != nil {
			return err
		}
	}
	if err := w.c.roundTrip(5 * time.Second); err != nil {
		return err
	}
	if w.out, err = pickOutput(w.outputs, output); err != nil {
		return err
	}
	if err := w.setupCapture(); err != nil {
		return err
	}
	return w.setupInput()
}

func (w *Wayland) outputEvents(o *wlOutput) wlHandler {
	return func(op uint16, e *wlEvent) {
		w.inputMu.Lock()
		defer w.inputMu.Unlock()
		switch op {
		case 0: // geometry: x, y, ...
			o.x, o.y = e.int(), e.int()
		case 1: // mode: flags, width, height, refresh
			flags, width, height := e.uint(), e.int(), e.int()
			if flags&1 != 0 { // current
				o.width, o.height = width, height
			}
		case 2: // done
			o.done = true
		case 4: // name
			o.name = e.str()
		case 5: // description
			o.desc = e.str()
		}
	}
}

// pickOutput chooses the output to show: the one named, or else the one
// at the layout's top-left corner (0,0), or else the first announced.
func pickOutput(outputs []*wlOutput, name string) (*wlOutput, error) {
	if len(outputs) == 0 {
		return nil, errors.New("the compositor announces no output (monitor)")
	}
	if name != "" {
		for _, o := range outputs {
			if o.name == name {
				return o, nil
			}
		}
		return nil, fmt.Errorf("no output named %q; this compositor has %s", name, outputNames(outputs))
	}
	for _, o := range outputs {
		if o.x == 0 && o.y == 0 {
			return o, nil
		}
	}
	return outputs[0], nil
}

func outputNames(outputs []*wlOutput) string {
	var names []string
	for _, o := range outputs {
		n := o.name
		if n == "" {
			n = "(unnamed)"
		}
		names = append(names, fmt.Sprintf("%s %dx%d at %d,%d", n, o.width, o.height, o.x, o.y))
	}
	return strings.Join(names, ", ")
}

// Describe names the compositor's socket, the output and the protocols in
// use, for serve's start line.
func (w *Wayland) Describe() string {
	w.inputMu.Lock()
	defer w.inputMu.Unlock()
	name := w.out.name
	if name == "" {
		name = "output"
	}
	text := fmt.Sprintf("Wayland %s, %s (%s", w.socket, name, w.method)
	if len(w.outputs) > 1 {
		text += "; outputs: " + outputNames(w.outputs) + "; --output picks one"
	}
	return text + ")"
}

// Monitors returns all bound compositor outputs with Primary and Active flags.
func (w *Wayland) Monitors() []Monitor {
	w.inputMu.Lock()
	defer w.inputMu.Unlock()
	return w.monitorsLocked()
}

func (w *Wayland) monitorsLocked() []Monitor {
	primaryIdx := -1
	for i, o := range w.outputs {
		if o.x == 0 && o.y == 0 {
			primaryIdx = i
			break
		}
	}
	if primaryIdx < 0 && len(w.outputs) > 0 {
		primaryIdx = 0
	}
	out := make([]Monitor, len(w.outputs))
	for i, o := range w.outputs {
		out[i] = Monitor{
			Name:    o.name,
			X:       int(o.x),
			Y:       int(o.y),
			Width:   int(o.width),
			Height:  int(o.height),
			Primary: i == primaryIdx,
			Active:  o == w.out,
		}
	}
	return out
}

// SelectMonitor switches live capture and virtual pointer targeting to the
// named output.
func (w *Wayland) SelectMonitor(name string) error {
	w.captureMu.Lock()
	defer w.captureMu.Unlock()

	w.inputMu.Lock()
	mons := w.monitorsLocked()
	idx, err := findMonitor(mons, name)
	if err != nil {
		w.inputMu.Unlock()
		return err
	}
	target := w.outputs[idx]
	if target == w.out {
		w.inputMu.Unlock()
		return nil
	}
	w.inputMu.Unlock()

	newCap, newMethod, err := w.newCaptureFor(target)
	if err != nil {
		return err
	}
	var newPtr uint32
	if w.pointerMgr != 0 && w.seat != 0 {
		newPtr, err = w.newPointerFor(target)
		if err != nil {
			newCap.close()
			return err
		}
		if err := w.c.roundTrip(5 * time.Second); err != nil {
			newCap.close()
			return err
		}
	}

	w.inputMu.Lock()
	oldCap := w.capture
	oldPtr := w.pointer
	w.out = target
	w.capture = newCap
	w.method = newMethod
	if newPtr != 0 {
		w.pointer = newPtr
	}
	if oldPtr != 0 && newPtr != 0 {
		w.c.send(oldPtr, 8, nil) // zwlr_virtual_pointer_v1.destroy
	}
	w.inputMu.Unlock()

	if oldCap != nil {
		oldCap.close()
	}
	return nil
}

// captureEnv names the capture protocol to use instead of the first the
// compositor offers: "wlr-screencopy" or "ext-image-copy-capture".
const captureEnv = "RUSTOPVIEWER_WAYLAND_CAPTURE"

func (w *Wayland) setupCapture() error {
	c, method, err := w.newCaptureFor(w.out)
	if err != nil {
		return err
	}
	w.capture, w.method = c, method
	return nil
}

func (w *Wayland) newCaptureFor(out *wlOutput) (capturer, string, error) {
	force := os.Getenv(captureEnv)
	if force != "" && force != "wlr-screencopy" && force != "ext-image-copy-capture" {
		return nil, "", fmt.Errorf("%s is wlr-screencopy or ext-image-copy-capture, not %q", captureEnv, force)
	}
	if g, ok := w.globals["ext_image_copy_capture_manager_v1"]; ok && force != "wlr-screencopy" {
		if src, ok := w.globals["ext_output_image_capture_source_manager_v1"]; ok {
			c, err := newExtCapture(w, out, g, src)
			return c, "ext-image-copy-capture-v1", err
		}
	}
	if g, ok := w.globals["zwlr_screencopy_manager_v1"]; ok && force != "ext-image-copy-capture" {
		c, err := newWlrCapture(w, out, g)
		return c, "wlr-screencopy-unstable-v1", err
	}
	return nil, "", errors.New("the compositor offers no screen capture protocol RustOp Viewer speaks (ext-image-copy-capture-v1 or wlr-screencopy-unstable-v1); GNOME and KDE offer screen capture only through the desktop portal")
}

func (w *Wayland) newPointerFor(out *wlOutput) (uint32, error) {
	ptr := w.c.newID(nil)
	var err error
	if w.pointerVer >= 2 {
		// create_virtual_pointer_with_output: absolute motion maps onto
		// this output alone.
		err = w.c.send(w.pointerMgr, 2, new(wlRequest).uint(w.seat).uint(out.id).uint(ptr))
	} else {
		err = w.c.send(w.pointerMgr, 0, new(wlRequest).uint(w.seat).uint(ptr))
	}
	if err != nil {
		return 0, err
	}
	return ptr, nil
}

func (w *Wayland) setupInput() error {
	if w.seat == 0 {
		return errors.New("the compositor offers no seat (wl_seat), so no input")
	}
	g, ok := w.globals["zwlr_virtual_pointer_manager_v1"]
	if !ok {
		return errors.New("the compositor offers no zwlr_virtual_pointer_manager_v1 (a virtual mouse)")
	}
	manager, version, err := w.c.bind(w.reg, g, 2, nil)
	if err != nil {
		return err
	}
	w.pointerMgr, w.pointerVer = manager, version
	if w.pointer, err = w.newPointerFor(w.out); err != nil {
		return err
	}
	g, ok = w.globals["zwp_virtual_keyboard_manager_v1"]
	if !ok {
		return errors.New("the compositor offers no zwp_virtual_keyboard_manager_v1 (a virtual keyboard)")
	}
	kbManager, _, err := w.c.bind(w.reg, g, 1, nil)
	if err != nil {
		return err
	}
	kb := w.c.newID(nil)
	if err := w.c.send(kbManager, 0, new(wlRequest).uint(w.seat).uint(kb)); err != nil {
		return err
	}
	w.keyboard = newVirtualKeyboard(w.c, kb)
	if err := w.keyboard.upload(); err != nil {
		return err
	}
	// A compositor that refuses a virtual device says so as a protocol
	// error; find out now rather than at the first click.
	return w.c.roundTrip(5 * time.Second)
}

// Size is the active output's size in pixels, as the last capture had it.
func (w *Wayland) Size() (int, int) {
	w.inputMu.Lock()
	cap := w.capture
	w.inputMu.Unlock()
	if cap == nil {
		return 0, 0
	}
	return cap.size()
}

// Capture returns the active output as BGRX bytes, 4 per pixel.
func (w *Wayland) Capture() ([]byte, error) {
	w.captureMu.Lock()
	defer w.captureMu.Unlock()
	w.inputMu.Lock()
	cap := w.capture
	w.inputMu.Unlock()
	if cap == nil {
		return nil, errors.New("no capture protocol is active")
	}
	pixels, _, _, err := cap.capture()
	return pixels, err
}

func (w *Wayland) now() uint32 { return uint32(time.Since(w.start).Milliseconds()) }

// Move puts the pointer at x, y in the output's pixels.
func (w *Wayland) Move(x, y int) error {
	width, height := w.Size()
	if width <= 0 || height <= 0 {
		return nil
	}
	w.inputMu.Lock()
	defer w.inputMu.Unlock()
	r := new(wlRequest).uint(w.now()).uint(uint32(clamp(x, width))).uint(uint32(clamp(y, height))).uint(uint32(width)).uint(uint32(height))
	if err := w.c.send(w.pointer, 1, r); err != nil { // motion_absolute
		return err
	}
	return w.c.send(w.pointer, 4, nil) // frame
}

// Button presses or releases button 1 (left), 2 (middle), 3 (right); 4/5
// scroll up/down and 6/7 left/right by one wheel notch on the press.
func (w *Wayland) Button(button int, down bool) error {
	w.inputMu.Lock()
	defer w.inputMu.Unlock()
	switch button {
	case 1, 2, 3:
		code := map[int]uint32{1: btnLeft, 2: btnMiddle, 3: btnRight}[button]
		state := uint32(0)
		if down {
			state = 1
		}
		if err := w.c.send(w.pointer, 2, new(wlRequest).uint(w.now()).uint(code).uint(state)); err != nil {
			return err
		}
	case 4, 5, 6, 7:
		if !down {
			return nil
		}
		axis, notch := uint32(0), int32(1) // vertical, down
		if button >= 6 {
			axis = 1 // horizontal
		}
		if button == 4 || button == 6 {
			notch = -1
		}
		if err := w.c.send(w.pointer, 5, new(wlRequest).uint(0)); err != nil { // axis_source: wheel
			return err
		}
		r := new(wlRequest).uint(w.now()).uint(axis).fixed(15 * float64(notch)).int(notch)
		if err := w.c.send(w.pointer, 7, r); err != nil { // axis_discrete
			return err
		}
	default:
		return nil
	}
	return w.c.send(w.pointer, 4, nil) // frame
}

// Key presses or releases the key for a keysym (see virtualKeyboard).
func (w *Wayland) Key(sym uint32, down, shiftHeld bool) error {
	w.inputMu.Lock()
	defer w.inputMu.Unlock()
	return w.keyboard.key(w.now(), sym, down, shiftHeld)
}

// Close ends the connection; the compositor removes the virtual devices
// and any clipboard text it held for us.
func (w *Wayland) Close() error { return w.c.Close() }

// shmBuffer is a wl_buffer in shared memory, mapped here too.
type shmBuffer struct {
	id, pool              uint32
	file                  *os.File
	data                  []byte
	width, height, stride int
	format                uint32
}

func (w *Wayland) newBuffer(width, height, stride int, format uint32) (*shmBuffer, error) {
	size := stride * height
	if width <= 0 || height <= 0 || stride < width*4 || size <= 0 || size > 1<<30 {
		return nil, fmt.Errorf("the compositor asks for a %dx%d buffer (stride %d) RustOp Viewer cannot make", width, height, stride)
	}
	f, err := sharedFile(size)
	if err != nil {
		return nil, err
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		f.Close()
		return nil, err
	}
	b := &shmBuffer{file: f, data: data, width: width, height: height, stride: stride, format: format}
	b.pool = w.c.newID(nil)
	if err := w.c.send(w.shm, 0, new(wlRequest).uint(b.pool).fd(int(f.Fd())).int(int32(size))); err != nil {
		b.free(w.c)
		return nil, err
	}
	b.id = w.c.newID(nil)
	r := new(wlRequest).uint(b.id).int(0).int(int32(width)).int(int32(height)).int(int32(stride)).uint(format)
	if err := w.c.send(b.pool, 0, r); err != nil {
		b.free(w.c)
		return nil, err
	}
	return b, nil
}

func (b *shmBuffer) free(c *wlConn) {
	if b.id != 0 {
		c.send(b.id, 0, nil) // wl_buffer.destroy
	}
	if b.pool != 0 {
		c.send(b.pool, 1, nil) // wl_shm_pool.destroy
	}
	syscall.Munmap(b.data)
	b.file.Close()
}

// bgrx copies the buffer out as BGRX rows without padding, flipped when
// the compositor wrote it bottom-up.
func (b *shmBuffer) bgrx(yInvert bool) []byte {
	out := make([]byte, b.width*b.height*4)
	row := b.width * 4
	for y := 0; y < b.height; y++ {
		src := y
		if yInvert {
			src = b.height - 1 - y
		}
		copy(out[y*row:(y+1)*row], b.data[src*b.stride:src*b.stride+row])
	}
	if b.format == shmABGR8888 || b.format == shmXBGR8888 {
		for i := 0; i+3 < len(out); i += 4 {
			out[i], out[i+2] = out[i+2], out[i]
		}
	}
	return out
}

// pickFormat chooses a format this program converts, the plainest first.
func pickFormat(formats []uint32) (uint32, bool) {
	rank := map[uint32]int{shmXRGB8888: 1, shmARGB8888: 2, shmXBGR8888: 3, shmABGR8888: 4}
	sort.Slice(formats, func(i, j int) bool {
		ri, rj := rank[formats[i]], rank[formats[j]]
		if ri == 0 {
			ri = 99
		}
		if rj == 0 {
			rj = 99
		}
		return ri < rj
	})
	if len(formats) > 0 && rank[formats[0]] != 0 {
		return formats[0], true
	}
	return 0, false
}

// frameResult is how one capture ended.
type frameResult struct {
	ok      bool
	reason  uint32 // ext: failure_reason
	yInvert bool
	damaged bool
}

// extCapture reads an output through ext-image-copy-capture-v1: one
// session for the output, one buffer reused while its size and format
// hold, one frame at a time. The compositor waits with a frame until
// the output changes, and says which parts did.
type extCapture struct {
	w       *Wayland
	manager uint32
	source  uint32
	session uint32

	mu          sync.Mutex
	width       int // buffer constraints, as last announced
	height      int
	formats     []uint32
	pending     []uint32 // formats of a batch not yet done
	constraints chan struct{}
	stopped     bool

	buf     *shmBuffer
	fresh   bool // buf not captured into yet: damage all of it
	frame   uint32
	results chan frameResult
	last    []byte
	lastW   int
	lastH   int
}

func newExtCapture(w *Wayland, out *wlOutput, g, sourceGlobal wlGlobal) (*extCapture, error) {
	if w.extMgr == 0 {
		mgr, _, err := w.c.bind(w.reg, g, 1, nil)
		if err != nil {
			return nil, err
		}
		w.extMgr = mgr
	}
	if w.extSrcMgr == 0 {
		sources, _, err := w.c.bind(w.reg, sourceGlobal, 1, nil)
		if err != nil {
			return nil, err
		}
		w.extSrcMgr = sources
	}
	source := w.c.newID(nil)
	if err := w.c.send(w.extSrcMgr, 0, new(wlRequest).uint(source).uint(out.id)); err != nil {
		return nil, err
	}
	x := &extCapture{w: w, manager: w.extMgr, source: source, constraints: make(chan struct{}, 1)}
	x.session = w.c.newID(x.sessionEvent)
	// options 0: the pointer is left out; the browser shows its own.
	if err := w.c.send(w.extMgr, 0, new(wlRequest).uint(x.session).uint(source).uint(0)); err != nil {
		return nil, err
	}
	if err := x.waitConstraints(5 * time.Second); err != nil {
		x.close()
		return nil, err
	}
	return x, nil
}

func (x *extCapture) close() {
	if x.frame != 0 {
		x.w.c.send(x.frame, 0, nil) // destroy
		x.frame = 0
	}
	if x.buf != nil {
		x.buf.free(x.w.c)
		x.buf = nil
	}
	if x.session != 0 {
		x.w.c.send(x.session, 1, nil) // destroy
		x.session = 0
	}
	if x.source != 0 {
		x.w.c.send(x.source, 0, nil) // destroy
		x.source = 0
	}
}

func (x *extCapture) sessionEvent(op uint16, e *wlEvent) {
	x.mu.Lock()
	defer x.mu.Unlock()
	switch op {
	case 0: // buffer_size
		x.width, x.height = int(e.uint()), int(e.uint())
	case 1: // shm_format
		x.pending = append(x.pending, e.uint())
	case 4: // done
		x.formats, x.pending = x.pending, nil
		select {
		case x.constraints <- struct{}{}:
		default:
		}
	case 5: // stopped
		x.stopped = true
		select {
		case x.constraints <- struct{}{}:
		default:
		}
	}
}

func (x *extCapture) waitConstraints(timeout time.Duration) error {
	select {
	case <-x.constraints:
	case <-x.w.c.done:
		return x.w.c.closedErr()
	case <-time.After(timeout):
		return errors.New("the compositor did not describe the output's buffers in time")
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.stopped {
		return errors.New("the compositor stopped the capture session (the output is gone, or capture was refused)")
	}
	if x.width <= 0 || x.height <= 0 {
		return errors.New("the compositor gave the output no size")
	}
	return nil
}

func (x *extCapture) size() (int, int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.last != nil {
		return x.lastW, x.lastH
	}
	return x.width, x.height
}

// ensureBuffer makes a buffer matching the latest constraints.
func (x *extCapture) ensureBuffer() error {
	x.mu.Lock()
	width, height, formats, stopped := x.width, x.height, append([]uint32(nil), x.formats...), x.stopped
	x.mu.Unlock()
	if stopped {
		return errors.New("the compositor stopped the capture session (the output is gone, or capture was refused)")
	}
	format, ok := pickFormat(formats)
	if !ok {
		return fmt.Errorf("the compositor offers no shared-memory format RustOp Viewer reads (offered: %#x)", formats)
	}
	if b := x.buf; b != nil && b.width == width && b.height == height && b.format == format {
		return nil
	}
	if x.buf != nil {
		x.buf.free(x.w.c)
		x.buf = nil
	}
	b, err := x.w.newBuffer(width, height, width*4, format)
	if err != nil {
		return err
	}
	x.buf, x.fresh = b, true
	return nil
}

// capture returns the newest frame: one the compositor finishes within
// captureWait, else the last one (the output has not changed). A frame
// asked for stays asked for until it comes.
func (x *extCapture) capture() ([]byte, int, int, error) {
	for attempt := 0; attempt < 3; attempt++ {
		if x.frame == 0 {
			if err := x.ensureBuffer(); err != nil {
				return nil, 0, 0, err
			}
			if err := x.startFrame(); err != nil {
				return nil, 0, 0, err
			}
		}
		wait := captureWait
		if x.last == nil {
			wait = 5 * time.Second // the first frame comes at once
		}
		select {
		case r := <-x.results:
			x.w.c.send(x.frame, 0, nil) // destroy
			x.frame = 0
			if r.ok {
				pixels := x.buf.bgrx(false)
				x.fresh = false
				x.mu.Lock()
				x.last, x.lastW, x.lastH = pixels, x.buf.width, x.buf.height
				x.mu.Unlock()
				return pixels, x.buf.width, x.buf.height, nil
			}
			if r.reason == 2 { // stopped
				return nil, 0, 0, errors.New("the compositor stopped the capture session (the output is gone, or capture was refused)")
			}
			// buffer_constraints or unknown: new constraints may be on
			// their way; take them and try again.
			x.w.c.roundTrip(time.Second)
			if x.buf != nil {
				x.buf.free(x.w.c)
				x.buf = nil
			}
		case <-x.w.c.done:
			return nil, 0, 0, x.w.c.closedErr()
		case <-time.After(wait):
			x.mu.Lock()
			last, lw, lh := x.last, x.lastW, x.lastH
			x.mu.Unlock()
			if last == nil {
				return nil, 0, 0, errors.New("the compositor sent no frame (with Hyprland's permissions on, allow screencopy for rustopviewer)")
			}
			return last, lw, lh, nil
		}
	}
	return nil, 0, 0, errors.New("the compositor refused the capture buffer three times")
}

func (x *extCapture) startFrame() error {
	results := make(chan frameResult, 1)
	var damaged bool
	x.results = results
	x.frame = x.w.c.newID(func(op uint16, e *wlEvent) {
		switch op {
		case 1: // damage
			damaged = true
		case 3: // ready
			results <- frameResult{ok: true, damaged: damaged}
		case 4: // failed
			results <- frameResult{reason: e.uint()}
		}
	})
	c := x.w.c
	if err := c.send(x.session, 0, new(wlRequest).uint(x.frame)); err != nil { // create_frame
		return err
	}
	if err := c.send(x.frame, 1, new(wlRequest).uint(x.buf.id)); err != nil { // attach_buffer
		return err
	}
	// The buffer holds the last frame, so only what changed since needs
	// copying, which the compositor adds itself; a new buffer needs all.
	if x.fresh {
		r := new(wlRequest).int(0).int(0).int(int32(x.buf.width)).int(int32(x.buf.height))
		if err := c.send(x.frame, 2, r); err != nil { // damage_buffer
			return err
		}
	}
	return c.send(x.frame, 3, nil) // capture
}

// wlrCapture reads an output through wlr-screencopy-unstable-v1: a frame
// object per capture, which names the buffer it wants, then copies into
// it once the output has changed (copy_with_damage).
type wlrCapture struct {
	w       *Wayland
	outID   uint32
	manager uint32
	version uint32
	// bufferWait overrides the 5s buffer negotiation timeout in tests.
	bufferWait time.Duration

	mu    sync.Mutex
	buf   *shmBuffer
	frame uint32
	res   chan frameResult
	ask   chan [4]uint32 // format, width, height, stride
	last  []byte
	lastW int
	lastH int
}

func newWlrCapture(w *Wayland, out *wlOutput, g wlGlobal) (*wlrCapture, error) {
	if w.wlrMgr == 0 {
		mgr, version, err := w.c.bind(w.reg, g, 3, nil)
		if err != nil {
			return nil, err
		}
		w.wlrMgr, w.wlrVer = mgr, version
	}
	x := &wlrCapture{w: w, outID: out.id, manager: w.wlrMgr, version: w.wlrVer}
	// The first frame tells the size.
	if _, _, _, err := x.capture(); err != nil {
		x.close()
		return nil, err
	}
	return x, nil
}

func (x *wlrCapture) close() {
	if x.frame != 0 {
		x.endFrame()
	}
	if x.buf != nil {
		x.buf.free(x.w.c)
		x.buf = nil
	}
}

func (x *wlrCapture) size() (int, int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.lastW, x.lastH
}

func (x *wlrCapture) startFrame() error {
	res := make(chan frameResult, 1)
	ask := make(chan [4]uint32, 1)
	var offers [][4]uint32
	var yInvert bool
	version := x.version
	x.res, x.ask = res, ask
	pick := func() {
		var formats []uint32
		for _, o := range offers {
			formats = append(formats, o[0])
		}
		f, ok := pickFormat(formats)
		for _, o := range offers {
			if ok && o[0] == f {
				ask <- o
				return
			}
		}
		ask <- [4]uint32{}
	}
	x.frame = x.w.c.newID(func(op uint16, e *wlEvent) {
		switch op {
		case 0: // buffer: format, width, height, stride
			offers = append(offers, [4]uint32{e.uint(), e.uint(), e.uint(), e.uint()})
			if version < 3 {
				pick()
			}
		case 1: // flags
			yInvert = e.uint()&1 != 0
		case 2: // ready
			res <- frameResult{ok: true, yInvert: yInvert}
		case 3: // failed
			res <- frameResult{}
		case 6: // buffer_done
			pick()
		}
	})
	// capture_output: overlay_cursor 0, the browser shows its own.
	return x.w.c.send(x.manager, 0, new(wlRequest).uint(x.frame).int(0).uint(x.outID))
}

func (x *wlrCapture) capture() ([]byte, int, int, error) {
	if x.frame == 0 {
		if err := x.startFrame(); err != nil {
			return nil, 0, 0, err
		}
		var o [4]uint32
		bufferWait := x.bufferWait
		if bufferWait <= 0 {
			bufferWait = 5 * time.Second
		}
		timer := time.NewTimer(bufferWait)
		select {
		case o = <-x.ask:
			timer.Stop()
		case r := <-x.res:
			timer.Stop()
			if !r.ok {
				x.endFrame()
				return nil, 0, 0, errors.New("the compositor refused to capture the output")
			}
		case <-x.w.c.done:
			timer.Stop()
			return nil, 0, 0, x.w.c.closedErr()
		case <-timer.C:
			x.endFrame()
			return nil, 0, 0, errors.New("the compositor did not describe the capture buffer in time")
		}
		if o[1] == 0 {
			x.endFrame()
			return nil, 0, 0, errors.New("the compositor offers no shared-memory format RustOp Viewer reads")
		}
		if b := x.buf; b == nil || b.format != o[0] || b.width != int(o[1]) || b.height != int(o[2]) || b.stride != int(o[3]) {
			if b != nil {
				b.free(x.w.c)
				x.buf = nil
			}
			b, err := x.w.newBuffer(int(o[1]), int(o[2]), int(o[3]), o[0])
			if err != nil {
				x.endFrame()
				return nil, 0, 0, err
			}
			x.buf = b
		}
		op := uint16(2) // copy_with_damage: waits until the output changes
		if x.version < 2 || x.last == nil {
			op = 0 // copy: at once
		}
		if err := x.w.c.send(x.frame, op, new(wlRequest).uint(x.buf.id)); err != nil {
			x.endFrame()
			return nil, 0, 0, err
		}
	}
	wait := captureWait
	if x.last == nil {
		wait = 5 * time.Second
	}
	select {
	case r := <-x.res:
		x.endFrame()
		if !r.ok {
			return nil, 0, 0, errors.New("the compositor failed to capture the output (with Hyprland's permissions on, allow screencopy for rustopviewer)")
		}
		pixels := x.buf.bgrx(r.yInvert)
		x.mu.Lock()
		x.last, x.lastW, x.lastH = pixels, x.buf.width, x.buf.height
		x.mu.Unlock()
		return pixels, x.buf.width, x.buf.height, nil
	case <-x.w.c.done:
		return nil, 0, 0, x.w.c.closedErr()
	case <-time.After(wait):
		x.mu.Lock()
		defer x.mu.Unlock()
		if x.last == nil {
			return nil, 0, 0, errors.New("the compositor sent no frame")
		}
		return x.last, x.lastW, x.lastH, nil
	}
}

func (x *wlrCapture) endFrame() {
	x.w.c.send(x.frame, 1, nil) // destroy
	x.frame = 0
}
