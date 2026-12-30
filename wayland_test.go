//go:build linux

package main

// Tests for the Wayland host against a fake compositor on a socket the
// test owns: the wire encoding, then each protocol's message flow (the
// registry, outputs, both capture protocols, the virtual pointer and
// keyboard, and the clipboard both ways). Nothing here reaches a real
// desktop.

import (
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestWireEncoding(t *testing.T) {
	r := new(wlRequest).uint(7).int(-2).fixed(15).fixed(-1.5).str("abc").str("").array([]byte{1, 2, 3, 4, 5})
	msg := encodeMessage(3, 9, r.b)
	want := []uint32{3, uint32(len(msg))<<16 | 9, 7, uint32(0xfffffffe), 15 * 256, uint32(0xfffffe80)}
	for i, w := range want {
		if got := ne.Uint32(msg[i*4:]); got != w {
			t.Fatalf("word %d: %#x, want %#x", i, got, w)
		}
	}
	rest := msg[len(want)*4:]
	// "abc" is 4 bytes with its NUL, no padding; "" is a length of 1 and a
	// NUL padded to 4; the array is 5 bytes padded to 8.
	wantRest := []byte{4, 0, 0, 0, 'a', 'b', 'c', 0, 1, 0, 0, 0, 0, 0, 0, 0, 5, 0, 0, 0, 1, 2, 3, 4, 5, 0, 0, 0}
	if ne.Uint32([]byte{1, 0, 0, 0}) != 1 { // big-endian machine: lengths differ in byte order
		t.Skip("byte layout checked on little-endian machines")
	}
	if !bytes.Equal(rest, wantRest) {
		t.Fatalf("strings and array: % x, want % x", rest, wantRest)
	}
	e := &wlEvent{b: msg[8:], fds: new([]int)}
	if e.uint() != 7 || e.int() != -2 || e.int() != 15*256 || e.int() != -384 || e.str() != "abc" || e.str() != "" || !bytes.Equal(e.array(), []byte{1, 2, 3, 4, 5}) || e.err != nil {
		t.Fatal("decoding gave back something else")
	}
	if e.uint(); e.err == nil {
		t.Fatal("reading past the end is not an error")
	}
	if fd := (&wlEvent{fds: new([]int)}).fd(); fd != -1 {
		t.Fatal("a missing file descriptor is not reported")
	}
}

// fakeCompositor speaks the compositor's side of the protocols the host
// uses, records what it was sent, and lets a test act as another program.
type fakeCompositor struct {
	t       *testing.T
	conn    *net.UnixConn
	ready   chan struct{} // closed once conn is set
	globals []string
	width   int32
	height  int32
	outputs [][2]int32 // positions; names are OUT-1, OUT-2, ...

	mu        sync.Mutex
	objs      map[uint32]string
	pools     map[uint32][]byte
	buffers   map[uint32][]byte // buffer id -> its bytes in the pool
	stride    map[uint32]int32
	frames    int
	keymap    string
	keys      [][2]uint32 // key code, state
	mods      []uint32
	motions   [][4]uint32
	buttons   [][2]uint32
	axes      [][2]int32 // axis, discrete
	frameEnds int
	pasted    []string
	sources   []uint32
	selection uint32 // our client's source that holds the selection
	offers    uint32
	remote    string // text the "other program" offers
	damage             [][4]int32
	captures           int
	stallNextWlrBuffer bool
	wlrDestroyed       []uint32
}

func newFakeCompositor(t *testing.T, globals ...string) (*fakeCompositor, string) {
	return newFakeCompositorWith(t, nil, globals...)
}

// newFakeCompositorWith lets setup change the fake before it serves.
func newFakeCompositorWith(t *testing.T, setup func(*fakeCompositor), globals ...string) (*fakeCompositor, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "wayland-test")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeCompositor{t: t, globals: globals, width: 64, height: 32, outputs: [][2]int32{{0, 0}},
		objs: map[uint32]string{1: "wl_display"}, pools: map[uint32][]byte{}, buffers: map[uint32][]byte{}, stride: map[uint32]int32{}, ready: make(chan struct{})}
	if setup != nil {
		setup(f)
	}
	go func() {
		// A connection that closes before saying anything is a probe
		// (findWaylandSocket); the first that speaks is the client.
		for {
			conn, err := l.AcceptUnix()
			if err != nil {
				return
			}
			first := make([]byte, 1)
			if n, _ := conn.Read(first); n == 0 {
				conn.Close()
				continue
			}
			l.Close()
			f.conn = conn
			close(f.ready)
			f.serve(first)
			return
		}
	}()
	t.Cleanup(func() {
		l.Close()
		select {
		case <-f.ready:
			f.conn.Close()
		default:
		}
	})
	return f, path
}

func (f *fakeCompositor) send(object uint32, opcode uint16, r *wlRequest) {
	<-f.ready
	if r == nil {
		r = new(wlRequest)
	}
	var oob []byte
	if len(r.fds) > 0 {
		oob = syscall.UnixRights(r.fds...)
	}
	f.conn.WriteMsgUnix(encodeMessage(object, opcode, r.b), oob, nil)
	for _, fd := range r.fds {
		syscall.Close(fd)
	}
}

func (f *fakeCompositor) serve(buf []byte) {
	var fds []int
	data := make([]byte, 65536)
	oob := make([]byte, syscall.CmsgSpace(28*4))
	for {
		n, oobn, _, _, err := f.conn.ReadMsgUnix(data, oob)
		if oobn > 0 {
			msgs, _ := syscall.ParseSocketControlMessage(oob[:oobn])
			for i := range msgs {
				got, _ := syscall.ParseUnixRights(&msgs[i])
				fds = append(fds, got...)
			}
		}
		if n > 0 {
			buf = append(buf, data[:n]...)
		}
		for len(buf) >= 8 {
			size := int(ne.Uint32(buf[4:]) >> 16)
			if len(buf) < size {
				break
			}
			object, opcode := ne.Uint32(buf), uint16(ne.Uint32(buf[4:]))
			f.request(object, opcode, &wlEvent{b: buf[8:size], fds: &fds})
			buf = buf[size:]
		}
		if err != nil || n == 0 {
			return
		}
	}
}

func (f *fakeCompositor) request(object uint32, op uint16, e *wlEvent) {
	f.mu.Lock()
	iface := f.objs[object]
	f.mu.Unlock()
	set := func(id uint32, iface string) {
		f.mu.Lock()
		f.objs[id] = iface
		f.mu.Unlock()
	}
	switch iface + "." + string(rune('0'+op)) {
	case "wl_display.0": // sync
		cb := e.uint()
		f.send(cb, 0, new(wlRequest).uint(0))
		f.send(1, 1, new(wlRequest).uint(cb))
	case "wl_display.1": // get_registry
		reg := e.uint()
		set(reg, "wl_registry")
		for i, g := range f.globals {
			version := uint32(1)
			switch g {
			case "wl_output":
				version = 4
			case "zwlr_virtual_pointer_manager_v1":
				version = 2
			case "zwlr_screencopy_manager_v1":
				version = 3
			}
			f.send(reg, 0, new(wlRequest).uint(uint32(i+1)).str(g).uint(version))
		}
	case "wl_registry.0": // bind
		name, iface, _, id := e.uint(), e.str(), e.uint(), e.uint()
		set(id, iface)
		if iface == "wl_output" {
			n := 0
			for i := uint32(1); i < name; i++ {
				if f.globals[i-1] == "wl_output" {
					n++
				}
			}
			pos := f.outputs[n]
			f.send(id, 0, new(wlRequest).int(pos[0]).int(pos[1]).int(0).int(0).int(0).str("make").str("model").int(0))
			f.send(id, 1, new(wlRequest).uint(1).int(f.width+int32(n)).int(f.height).int(60000))
			f.send(id, 4, new(wlRequest).str("OUT-"+string(rune('1'+n))))
			f.send(id, 2, nil)
		}
	case "wl_shm.0": // create_pool
		id, fd, size := e.uint(), e.fd(), e.int()
		mem, err := syscall.Mmap(fd, 0, int(size), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		syscall.Close(fd)
		if err != nil {
			f.t.Errorf("mmap pool: %v", err)
			return
		}
		set(id, "wl_shm_pool")
		f.mu.Lock()
		f.pools[id] = mem
		f.mu.Unlock()
	case "wl_shm_pool.0": // create_buffer
		id, offset, _, h, stride, _ := e.uint(), e.int(), e.int(), e.int(), e.int(), e.uint()
		set(id, "wl_buffer")
		f.mu.Lock()
		f.buffers[id] = f.pools[object][offset : offset+h*stride]
		f.stride[id] = stride
		f.mu.Unlock()
	case "ext_output_image_capture_source_manager_v1.0":
		set(e.uint(), "ext_image_capture_source_v1")
	case "ext_image_copy_capture_manager_v1.0": // create_session
		session := e.uint()
		set(session, "ext_image_copy_capture_session_v1")
		f.send(session, 0, new(wlRequest).uint(uint32(f.width)).uint(uint32(f.height)))
		f.send(session, 1, new(wlRequest).uint(0x34325258)) // a format we do not read
		f.send(session, 1, new(wlRequest).uint(shmXRGB8888))
		f.send(session, 4, nil)
	case "ext_image_copy_capture_session_v1.0": // create_frame
		set(e.uint(), "ext_image_copy_capture_frame_v1")
	case "ext_image_copy_capture_frame_v1.1": // attach_buffer
		f.mu.Lock()
		f.objs[object] = "ext_image_copy_capture_frame_v1"
		f.buffers[object] = f.buffers[e.uint()]
		f.mu.Unlock()
	case "ext_image_copy_capture_frame_v1.2": // damage_buffer
		f.mu.Lock()
		f.damage = append(f.damage, [4]int32{e.int(), e.int(), e.int(), e.int()})
		f.mu.Unlock()
	case "ext_image_copy_capture_frame_v1.3": // capture
		f.mu.Lock()
		f.captures++
		hold := f.captures > 2 // the third and later wait for a change
		f.mu.Unlock()
		if hold {
			return
		}
		f.paint(object, f.width*4, false)
		f.send(object, 1, new(wlRequest).int(0).int(0).int(f.width).int(f.height))
		f.send(object, 3, nil) // ready
	case "zwlr_screencopy_manager_v1.0": // capture_output
		frame := e.uint()
		set(frame, "zwlr_screencopy_frame_v1")
		f.mu.Lock()
		stall := f.stallNextWlrBuffer
		f.stallNextWlrBuffer = false
		f.mu.Unlock()
		if stall {
			return
		}
		stride := f.width*4 + 16 // padded rows
		f.send(frame, 0, new(wlRequest).uint(shmXBGR8888).uint(uint32(f.width)).uint(uint32(f.height)).uint(uint32(stride)))
		f.send(frame, 6, nil) // buffer_done
	case "zwlr_screencopy_frame_v1.1": // destroy
		f.mu.Lock()
		f.wlrDestroyed = append(f.wlrDestroyed, object)
		f.mu.Unlock()
	case "zwlr_screencopy_frame_v1.0", "zwlr_screencopy_frame_v1.2": // copy, copy_with_damage
		buffer := e.uint()
		f.mu.Lock()
		f.buffers[object] = f.buffers[buffer]
		stride := f.stride[buffer]
		f.mu.Unlock()
		f.paint(object, stride, true)
		f.send(object, 1, new(wlRequest).uint(1)) // flags: y_invert
		f.send(object, 2, new(wlRequest).uint(0).uint(0).uint(0))
	case "zwlr_virtual_pointer_manager_v1.2": // create_virtual_pointer_with_output
		e.uint()
		e.uint()
		set(e.uint(), "zwlr_virtual_pointer_v1")
	case "zwlr_virtual_pointer_v1.1": // motion_absolute
		e.uint()
		m := [4]uint32{e.uint(), e.uint(), e.uint(), e.uint()}
		f.mu.Lock()
		f.motions = append(f.motions, m)
		f.mu.Unlock()
	case "zwlr_virtual_pointer_v1.2": // button
		e.uint()
		b := [2]uint32{e.uint(), e.uint()}
		f.mu.Lock()
		f.buttons = append(f.buttons, b)
		f.mu.Unlock()
	case "zwlr_virtual_pointer_v1.7": // axis_discrete
		e.uint()
		axis, value, discrete := e.int(), e.int(), e.int()
		if value != 15*256*discrete {
			f.t.Errorf("axis value %d for %d notches", value, discrete)
		}
		f.mu.Lock()
		f.axes = append(f.axes, [2]int32{axis, discrete})
		f.mu.Unlock()
	case "zwlr_virtual_pointer_v1.4": // frame
		f.mu.Lock()
		f.frameEnds++
		f.mu.Unlock()
	case "zwp_virtual_keyboard_manager_v1.0":
		e.uint()
		set(e.uint(), "zwp_virtual_keyboard_v1")
	case "zwp_virtual_keyboard_v1.0": // keymap
		format, fd, size := e.uint(), e.fd(), e.uint()
		text := make([]byte, size)
		_, err := syscall.Pread(fd, text, 0)
		syscall.Close(fd)
		if err != nil || format != 1 {
			f.t.Errorf("keymap: format %d, %v", format, err)
		}
		f.mu.Lock()
		f.keymap = string(text)
		f.mu.Unlock()
	case "zwp_virtual_keyboard_v1.1": // key
		e.uint()
		k := [2]uint32{e.uint(), e.uint()}
		f.mu.Lock()
		f.keys = append(f.keys, k)
		f.mu.Unlock()
	case "zwp_virtual_keyboard_v1.2": // modifiers
		mods := e.uint()
		f.mu.Lock()
		f.mods = append(f.mods, mods)
		f.mu.Unlock()
	case "ext_data_control_manager_v1.0": // create_data_source
		set(e.uint(), "ext_data_control_source_v1")
	case "ext_data_control_manager_v1.1": // get_data_device
		device := e.uint()
		set(device, "ext_data_control_device_v1")
		f.send(device, 1, new(wlRequest).uint(0)) // empty selection
	case "ext_data_control_device_v1.0": // set_selection: paste it, as a program would
		source := e.uint()
		f.mu.Lock()
		old := f.selection
		f.selection = source
		f.sources = append(f.sources, source)
		f.mu.Unlock()
		if old != 0 {
			f.send(old, 1, nil) // cancelled
		}
		var p [2]int
		syscall.Pipe2(p[:], syscall.O_CLOEXEC)
		f.send(source, 0, new(wlRequest).str("text/plain;charset=utf-8").fd(p[1]))
		r := os.NewFile(uintptr(p[0]), "paste")
		text, _ := io.ReadAll(r)
		r.Close()
		f.mu.Lock()
		f.pasted = append(f.pasted, string(text))
		f.mu.Unlock()
	case "ext_data_control_offer_v1.0": // receive
		mime, fd := e.str(), e.fd()
		if mime != "text/plain;charset=utf-8" {
			f.t.Errorf("asked for %q", mime)
		}
		f.mu.Lock()
		text := f.remote
		f.mu.Unlock()
		w := os.NewFile(uintptr(fd), "copy")
		io.WriteString(w, text)
		w.Close()
	}
}

// paint fills the buffer attached to a frame with a pattern the test can
// check: pixel (x, y) is R=frame, G=y, B=x, in XRGB8888 (bytes B G R X)
// or, rgb, XBGR8888 (bytes R G B X).
func (f *fakeCompositor) paint(frame uint32, stride int32, rgb bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frames++
	b := f.buffers[frame]
	for y := int32(0); y < f.height; y++ {
		for x := int32(0); x < f.width; x++ {
			i := y*stride + x*4
			b[i], b[i+1], b[i+2], b[i+3] = byte(x), byte(y), byte(f.frames), 0
			if rgb {
				b[i], b[i+2] = b[i+2], b[i]
			}
		}
	}
}

// copyOnRemote makes "another program" own the selection with text.
func (f *fakeCompositor) copyOnRemote(device uint32, text string) {
	f.mu.Lock()
	f.offers++
	id := 0xff000000 + f.offers
	f.objs[id] = "ext_data_control_offer_v1"
	f.remote = text
	old := f.selection
	f.selection = 0
	f.mu.Unlock()
	f.send(device, 0, new(wlRequest).uint(id))
	f.send(id, 0, new(wlRequest).str("TEXT"))
	f.send(id, 0, new(wlRequest).str("text/plain;charset=utf-8"))
	f.send(device, 1, new(wlRequest).uint(id))
	if old != 0 {
		f.send(old, 1, nil) // cancelled
	}
}

func (f *fakeCompositor) snapshot(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

var baseGlobals = []string{"wl_shm", "wl_seat", "wl_output", "zwlr_virtual_pointer_manager_v1", "zwp_virtual_keyboard_manager_v1", "ext_data_control_manager_v1"}

func dialFake(t *testing.T, globals ...string) (*fakeCompositor, *Wayland) {
	t.Helper()
	f, path := newFakeCompositor(t, append(append([]string(nil), baseGlobals...), globals...)...)
	w, err := DialWayland(path, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return f, w
}

func checkPattern(t *testing.T, pixels []byte, w, h int, frame byte, flipped bool) {
	t.Helper()
	if len(pixels) != w*h*4 {
		t.Fatalf("%d bytes for %dx%d", len(pixels), w, h)
	}
	for _, p := range [][2]int{{0, 0}, {w - 1, 0}, {3, h - 1}, {w / 2, h / 2}} {
		x, y := p[0], p[1]
		srcY := y
		if flipped {
			srcY = h - 1 - y
		}
		i := (y*w + x) * 4
		if pixels[i] != byte(x) || pixels[i+1] != byte(srcY) || pixels[i+2] != frame {
			t.Fatalf("pixel %d,%d is % x, want B=%d G=%d R=%d", x, y, pixels[i:i+4], x, srcY, frame)
		}
	}
}

func TestWaylandExtImageCopyCapture(t *testing.T) {
	f, w := dialFake(t, "zwlr_screencopy_manager_v1", "ext_image_copy_capture_manager_v1", "ext_output_image_capture_source_manager_v1")
	if w.method != "ext-image-copy-capture-v1" {
		t.Fatalf("capture through %s, want ext-image-copy-capture-v1 when both are offered", w.method)
	}
	if width, height := w.Size(); width != 64 || height != 32 {
		t.Fatalf("size %dx%d", width, height)
	}
	pixels, err := w.Capture()
	if err != nil {
		t.Fatal(err)
	}
	checkPattern(t, pixels, 64, 32, 1, false)
	pixels, err = w.Capture()
	if err != nil {
		t.Fatal(err)
	}
	checkPattern(t, pixels, 64, 32, 2, false)
	f.snapshot(func() {
		// The new buffer is damaged whole once; later frames reuse it and
		// leave the damage to the compositor.
		if len(f.damage) != 1 || f.damage[0] != [4]int32{0, 0, 64, 32} {
			t.Errorf("buffer damage %v, want one full rectangle", f.damage)
		}
	})
	// The third capture is held by the compositor (nothing changed): the
	// last frame comes back after the wait, and the capture stays asked.
	start := time.Now()
	pixels, err = w.Capture()
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < captureWait/2 {
		t.Fatal("a held capture returned at once")
	}
	checkPattern(t, pixels, 64, 32, 2, false)
}

func TestWaylandScreencopy(t *testing.T) {
	f, w := dialFake(t, "zwlr_screencopy_manager_v1")
	if w.method != "wlr-screencopy-unstable-v1" {
		t.Fatalf("capture through %s", w.method)
	}
	pixels, err := w.Capture()
	if err != nil {
		t.Fatal(err)
	}
	// The first frame was taken while dialling; rows are padded and the
	// compositor says they are bottom-up.
	checkPattern(t, pixels, 64, 32, 2, true)

	// A buffer-negotiation timeout must end the incomplete frame so the next
	// capture starts fresh instead of waiting forever.
	x := w.capture.(*wlrCapture)
	x.bufferWait = 50 * time.Millisecond
	f.mu.Lock()
	f.stallNextWlrBuffer = true
	beforeDestroyed := len(f.wlrDestroyed)
	f.mu.Unlock()
	if _, _, _, err := x.capture(); err == nil || !strings.Contains(err.Error(), "did not describe the capture buffer") {
		t.Fatalf("stalled negotiation: got %v", err)
	}
	if x.frame != 0 {
		t.Fatalf("timed-out screencopy frame was not cleared: %d", x.frame)
	}
	waitUntil(t, "timed-out frame destroy", func() bool {
		var n int
		f.snapshot(func() { n = len(f.wlrDestroyed) })
		return n > beforeDestroyed
	})
	if pixels, err = w.Capture(); err != nil {
		t.Fatalf("capture after negotiation timeout failed: %v", err)
	}
	checkPattern(t, pixels, 64, 32, 3, true)
}

func TestWaylandNoCapture(t *testing.T) {
	_, path := newFakeCompositor(t, baseGlobals...)
	_, err := DialWayland(path, "")
	if err == nil || !strings.Contains(err.Error(), "no screen capture protocol") {
		t.Fatalf("error %v", err)
	}
}

func TestWaylandPickOutput(t *testing.T) {
	// OUT-1 lies right of OUT-2.
	_, path := newFakeCompositorWith(t, func(f *fakeCompositor) { f.outputs = [][2]int32{{1920, 0}, {0, 0}} },
		append([]string{"wl_output"}, append(baseGlobals, "zwlr_screencopy_manager_v1")...)...)
	w, err := DialWayland(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if w.out.name != "OUT-2" {
		t.Fatalf("picked %s, want the output at 0,0", w.out.name)
	}
	if !strings.Contains(w.Describe(), "--output picks one") {
		t.Fatalf("Describe does not list the outputs: %s", w.Describe())
	}
	if _, err := pickOutput(w.outputs, "OUT-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := pickOutput(w.outputs, "HDMI-9"); err == nil || !strings.Contains(err.Error(), "OUT-1 64x32 at 1920,0") {
		t.Fatalf("unknown output: %v", err)
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestWaylandPointer(t *testing.T) {
	f, w := dialFake(t, "zwlr_screencopy_manager_v1")
	must(t, w.Move(10, 20))
	must(t, w.Move(500, -3)) // clamped to the output
	must(t, w.Button(1, true))
	must(t, w.Button(1, false))
	must(t, w.Button(3, true))
	must(t, w.Button(5, true))
	must(t, w.Button(5, false)) // a wheel release sends nothing
	must(t, w.Button(4, true))
	must(t, w.Button(6, true))
	must(t, w.c.roundTrip(time.Second))
	f.snapshot(func() {
		want := [][4]uint32{{10, 20, 64, 32}, {63, 0, 64, 32}}
		if len(f.motions) != 2 || f.motions[0] != want[0] || f.motions[1] != want[1] {
			t.Errorf("motions %v, want %v", f.motions, want)
		}
		if len(f.buttons) != 3 || f.buttons[0] != [2]uint32{btnLeft, 1} || f.buttons[1] != [2]uint32{btnLeft, 0} || f.buttons[2] != [2]uint32{btnRight, 1} {
			t.Errorf("buttons %v", f.buttons)
		}
		if len(f.axes) != 3 || f.axes[0] != [2]int32{0, 1} || f.axes[1] != [2]int32{0, -1} || f.axes[2] != [2]int32{1, -1} {
			t.Errorf("axes %v", f.axes)
		}
		if f.frameEnds != 8 {
			t.Errorf("%d frames, want one per event", f.frameEnds)
		}
	})
}

func TestWaylandKeyboard(t *testing.T) {
	f, w := dialFake(t, "zwlr_screencopy_manager_v1")
	must(t, w.c.roundTrip(time.Second))
	var first string
	f.snapshot(func() { first = f.keymap })
	for _, line := range []string{"<K30> = 38;", `key <K30> { type = "ALPHABETIC", [ U0061, U0041 ] };`, "key <K2> { type = \"TWO_LEVEL\", [ U0031, U0021 ] };", "modifier_map Control { <K29> };", "[ Return ]"} {
		if !strings.Contains(first, line) {
			t.Fatalf("keymap lacks %q", line)
		}
	}
	if !strings.HasSuffix(first, "\x00") {
		t.Fatal("keymap does not end in a NUL")
	}
	must(t, w.Key('a', true, false))
	must(t, w.Key('a', false, false))
	must(t, w.Key('!', true, false)) // Shift wrapped around it
	must(t, w.Key('!', false, false))
	must(t, w.Key(0xffe3, true, false)) // Control held: c then
	must(t, w.Key('c', true, false))
	must(t, w.Key('c', false, false))
	must(t, w.Key(0xffe3, false, false))
	must(t, w.Key(0x010020ac, true, false)) // € is no US key: a spare code, a new keymap
	must(t, w.Key(0x010020ac, false, false))
	must(t, w.c.roundTrip(time.Second))
	f.snapshot(func() {
		want := [][2]uint32{{30, 1}, {30, 0}, {42, 1}, {2, 1}, {2, 0}, {42, 0}, {29, 1}, {46, 1}, {46, 0}, {29, 0}, {183, 1}, {183, 0}}
		if len(f.keys) != len(want) {
			t.Fatalf("keys %v, want %v", f.keys, want)
		}
		for i := range want {
			if f.keys[i] != want[i] {
				t.Fatalf("keys %v, want %v", f.keys, want)
			}
		}
		wantMods := []uint32{modShift, 0, modControl, 0}
		if len(f.mods) != len(wantMods) {
			t.Fatalf("modifiers %v, want %v", f.mods, wantMods)
		}
		for i := range wantMods {
			if f.mods[i] != wantMods[i] {
				t.Fatalf("modifiers %v, want %v", f.mods, wantMods)
			}
		}
		if !strings.Contains(f.keymap, `key <K183> { type = "ONE_LEVEL", [ U20AC ] };`) {
			t.Fatal("the new keymap does not put € on the spare code")
		}
	})
}

func TestKeymapSpareCodes(t *testing.T) {
	k := newKeymap()
	if key, changed, ok := k.lookup('A', nil); !ok || changed || key != (wlKey{code: 30, shifted: true}) {
		t.Fatalf("A: %v %v %v", key, changed, ok)
	}
	if _, _, ok := k.lookup(0xfe50, nil); ok { // a dead key has no name here
		t.Fatal("a keysym without a name got a key")
	}
	// Every spare code taken, the next one reuses the oldest that is not
	// held down.
	pressed := map[uint32]bool{spareCodes[0]: true}
	for i := range spareCodes {
		if _, changed, _ := k.lookup(uint32(0x01000400+i), nil); !changed {
			t.Fatal("a new character did not change the keymap")
		}
	}
	key, changed, ok := k.lookup(0x01000500, pressed)
	if !ok || !changed || key.code != spareCodes[1] {
		t.Fatalf("got %v %v %v, want the second spare code", key, changed, ok)
	}
	if key, changed, _ := k.lookup(0x01000500, pressed); changed || key.code != spareCodes[1] {
		t.Fatal("a known character changed the keymap")
	}
}

func TestWaylandClipboard(t *testing.T) {
	f, w := dialFake(t, "zwlr_screencopy_manager_v1")
	cb, err := newWlClipboard(w)
	if err != nil {
		t.Fatal(err)
	}
	if text, err := cb.Text(); err != nil || text != "" {
		t.Fatalf("empty selection: %q, %v", text, err)
	}
	must(t, cb.SetText("héllo"))
	waitUntil(t, "the paste", func() bool {
		var n int
		f.snapshot(func() { n = len(f.pasted) })
		return n == 1
	})
	f.snapshot(func() {
		if f.pasted[0] != "héllo" {
			t.Errorf("pasted %q", f.pasted[0])
		}
	})
	if text, _ := cb.Text(); text != "héllo" {
		t.Fatalf("our own text reads back as %q", text)
	}
	must(t, cb.SetText("second"))
	waitUntil(t, "the second paste", func() bool {
		var n int
		f.snapshot(func() { n = len(f.pasted) })
		return n == 2
	})
	f.copyOnRemote(cb.device, "from the remote ✓")
	waitUntil(t, "our source to be cancelled", func() bool {
		cb.mu.Lock()
		defer cb.mu.Unlock()
		return cb.source == 0 && cb.current != 0
	})
	text, err := cb.Text()
	if err != nil || text != "from the remote ✓" {
		t.Fatalf("copied %q, %v", text, err)
	}
	if err := cb.SetText(strings.Repeat("x", maxClipboard+1)); err != errClipboardTooBig {
		t.Fatalf("too big: %v", err)
	}
	f.copyOnRemote(cb.device, strings.Repeat("y", maxClipboard+1))
	waitUntil(t, "the big offer", func() bool {
		cb.mu.Lock()
		defer cb.mu.Unlock()
		return cb.current == 0xff000002
	})
	if _, err := cb.Text(); err != errClipboardTooBig {
		t.Fatalf("too big from the remote: %v", err)
	}
}

func TestWaylandProtocolError(t *testing.T) {
	f, w := dialFake(t, "zwlr_screencopy_manager_v1")
	f.send(1, 0, new(wlRequest).uint(3).uint(1).str("bad thing"))
	waitUntil(t, "the connection to end", func() bool { return w.c.closedErr() != nil })
	if err := w.Move(1, 1); err == nil || !strings.Contains(err.Error(), "bad thing") {
		t.Fatalf("after a protocol error: %v", err)
	}
}

func TestFindWaylandSocket(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	if _, err := findWaylandSocket(""); err == nil || !strings.Contains(err.Error(), "no running Wayland compositor") || !strings.Contains(err.Error(), dir) {
		t.Fatalf("no socket: %v", err)
	}
	// A dead socket, a lock file and a plain file are passed over.
	dead, _ := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "wayland-0"), Net: "unix"})
	dead.SetUnlinkOnClose(false)
	dead.Close()
	os.WriteFile(filepath.Join(dir, "wayland-1.lock"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "wayland-2"), nil, 0o600)
	live, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "wayland-1"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	go func() {
		for {
			c, err := live.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if got, err := findWaylandSocket(""); err != nil || got != filepath.Join(dir, "wayland-1") {
		t.Fatalf("found %q, %v", got, err)
	}
	if got, err := findWaylandSocket("wayland-1"); err != nil || got != filepath.Join(dir, "wayland-1") {
		t.Fatalf("by name: %q, %v", got, err)
	}
	if _, err := findWaylandSocket("wayland-0"); err == nil {
		t.Fatal("a dead socket by name answered")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestOpenHostForBackend(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if _, _, _, _, err := openHostFor(serveOptions{backend: "vnc"}); err == nil || !strings.Contains(err.Error(), "auto, wayland or x11") {
		t.Fatalf("unknown backend: %v", err)
	}
	if _, _, _, _, err := openHostFor(serveOptions{backend: "wayland"}); err == nil || !strings.Contains(err.Error(), "no running Wayland compositor") {
		t.Fatalf("no compositor: %v", err)
	}
	if _, _, _, _, err := openHostFor(serveOptions{waylandDisplay: "wayland-9"}); err == nil || !strings.Contains(err.Error(), "wayland-9") {
		t.Fatalf("a named compositor that is not there: %v", err)
	}
	_, path := newFakeCompositor(t, append(baseGlobals, "zwlr_screencopy_manager_v1")...)
	screen, clip, closeHost, name, err := openHostFor(serveOptions{backend: "auto", waylandDisplay: path})
	if err != nil {
		t.Fatal(err)
	}
	defer closeHost()
	if clip == nil || !strings.Contains(name, "wlr-screencopy-unstable-v1") || !strings.Contains(name, "clipboard") {
		t.Fatalf("host %q, clipboard %v", name, clip)
	}
	if w, h := screen.Size(); w != 64 || h != 32 {
		t.Fatalf("size %dx%d", w, h)
	}
}
