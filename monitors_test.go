//go:build linux

package main

import (
	"net"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestVirtualDesktopMouse(t *testing.T) {
	primary := Monitor{Name: "DISPLAY1", X: 0, Y: 0, Width: 1920, Height: 1080, Primary: true}
	right := Monitor{Name: "DISPLAY2", X: 1920, Y: 0, Width: 1920, Height: 1080}
	left := Monitor{Name: "DISPLAY3", X: -1920, Y: 0, Width: 1920, Height: 1080}

	tests := []struct {
		name           string
		mon            Monitor
		x, y           int
		vx, vy, vw, vh int
		wantDX, wantDY int32
	}{
		{
			name:   "single primary origin",
			mon:    primary,
			x:      0,
			y:      0,
			vx:     0,
			vy:     0,
			vw:     1920,
			vh:     1080,
			wantDX: 0,
			wantDY: 0,
		},
		{
			name:   "single primary max corner",
			mon:    primary,
			x:      1919,
			y:      1079,
			vx:     0,
			vy:     0,
			vw:     1920,
			vh:     1080,
			wantDX: absolute(1919, 1920),
			wantDY: absolute(1079, 1080),
		},
		{
			name:   "right secondary origin sits at horizontal midpoint",
			mon:    right,
			x:      0,
			y:      0,
			vx:     0,
			vy:     0,
			vw:     3840,
			vh:     1080,
			wantDX: 32768,
			wantDY: 0,
		},
		{
			name:   "right secondary max corner",
			mon:    right,
			x:      1919,
			y:      1079,
			vx:     0,
			vy:     0,
			vw:     3840,
			vh:     1080,
			wantDX: virtualAbsolute(3839, 3840),
			wantDY: virtualAbsolute(1079, 1080),
		},
		{
			name:   "left secondary negative X origin",
			mon:    left,
			x:      0,
			y:      0,
			vx:     -1920,
			vy:     0,
			vw:     3840,
			vh:     1080,
			wantDX: 0,
			wantDY: 0,
		},
		{
			name:   "left secondary negative X right edge",
			mon:    left,
			x:      1919,
			y:      540,
			vx:     -1920,
			vy:     0,
			vw:     3840,
			vh:     1080,
			wantDX: virtualAbsolute(1919, 3840),
			wantDY: 32768,
		},
		{
			name:   "out-of-bounds clamped to monitor rectangle",
			mon:    right,
			x:      -500,
			y:      9999,
			vx:     0,
			vy:     0,
			vw:     3840,
			vh:     1080,
			wantDX: 32768,
			wantDY: virtualAbsolute(1079, 1080),
		},
		{
			name:   "out-of-bounds high X clamped",
			mon:    left,
			x:      5000,
			y:      -20,
			vx:     -1920,
			vy:     0,
			vw:     3840,
			vh:     1080,
			wantDX: virtualAbsolute(1919, 3840),
			wantDY: 0,
		},
		{
			name:   "zero virtual width guard",
			mon:    primary,
			x:      100,
			y:      100,
			vx:     0,
			vy:     0,
			vw:     0,
			vh:     1080,
			wantDX: 0,
			wantDY: 0,
		},
		{
			name:   "single pixel virtual height guard",
			mon:    primary,
			x:      100,
			y:      100,
			vx:     0,
			vy:     0,
			vw:     1920,
			vh:     1,
			wantDX: 0,
			wantDY: 0,
		},
		{
			name:   "zero monitor width guard",
			mon:    Monitor{Name: "BAD", Width: 0, Height: 1080},
			x:      100,
			y:      100,
			vx:     0,
			vy:     0,
			vw:     1920,
			vh:     1080,
			wantDX: 0,
			wantDY: 0,
		},
		{
			name:   "zero monitor height guard",
			mon:    Monitor{Name: "BAD", Width: 1920, Height: 0},
			x:      100,
			y:      100,
			vx:     0,
			vy:     0,
			vw:     1920,
			vh:     1080,
			wantDX: 0,
			wantDY: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dx, dy := virtualDesktopMouse(tc.mon, tc.x, tc.y, tc.vx, tc.vy, tc.vw, tc.vh)
			if dx != tc.wantDX || dy != tc.wantDY {
				t.Fatalf("got (%d, %d), want (%d, %d)", dx, dy, tc.wantDX, tc.wantDY)
			}
			if dx < 0 || dx > 65535 || dy < 0 || dy > 65535 {
				t.Fatalf("coordinates out of 0..65535: (%d, %d)", dx, dy)
			}
		})
	}
}

func TestFindMonitor(t *testing.T) {
	list := []Monitor{
		{Name: "DP-1", Width: 1920, Height: 1080, Primary: true},
		{Name: "HDMI-A-1", X: 1920, Width: 2560, Height: 1440},
	}
	idx, err := findMonitor(list, "HDMI-A-1")
	if err != nil || idx != 1 {
		t.Fatalf("findMonitor(HDMI-A-1) = (%d, %v), want (1, nil)", idx, err)
	}
	_, err = findMonitor(list, "NOPE")
	if err == nil {
		t.Fatal("expected error for unknown monitor name")
	}
	if !strings.Contains(err.Error(), "DP-1") || !strings.Contains(err.Error(), "HDMI-A-1") {
		t.Fatalf("error %q does not list available monitor names", err.Error())
	}
	if _, err := findMonitor(nil, "DP-1"); err == nil {
		t.Fatal("expected error for empty monitor list")
	}
}

type fakeOutputSpec struct {
	name          string
	x, y          int32
	width, height int32
}

// multiOutputCompositor is a minimal fake Wayland compositor that keeps
// per-output dimensions for wl_output and zwlr_screencopy_manager_v1 so
// live monitor switching can be verified without modifying wayland_test.go.
type multiOutputCompositor struct {
	t       *testing.T
	conn    *net.UnixConn
	ready   chan struct{}
	outputs []fakeOutputSpec
	globals []string

	mu            sync.Mutex
	objs          map[uint32]string
	outByObj      map[uint32]fakeOutputSpec
	pools         map[uint32][]byte
	buffers       map[uint32][]byte
	stride        map[uint32]int32
	frameSpec     map[uint32]fakeOutputSpec
	pointerOut    map[uint32]uint32
	pointerOrder  []uint32
	destroyedPtrs []uint32
	buttons       [][2]uint32
	frames        int
}

func newMultiOutputCompositor(t *testing.T, outputs []fakeOutputSpec) (*multiOutputCompositor, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "wayland-multi")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	globals := make([]string, 0, len(outputs)+4)
	for range outputs {
		globals = append(globals, "wl_output")
	}
	globals = append(globals,
		"wl_shm",
		"wl_seat",
		"zwlr_screencopy_manager_v1",
		"zwlr_virtual_pointer_manager_v1",
		"zwp_virtual_keyboard_manager_v1",
	)
	m := &multiOutputCompositor{
		t:          t,
		ready:      make(chan struct{}),
		outputs:    outputs,
		globals:    globals,
		objs:       map[uint32]string{1: "wl_display"},
		outByObj:   map[uint32]fakeOutputSpec{},
		pools:      map[uint32][]byte{},
		buffers:    map[uint32][]byte{},
		stride:     map[uint32]int32{},
		frameSpec:  map[uint32]fakeOutputSpec{},
		pointerOut: map[uint32]uint32{},
	}
	go func() {
		conn, err := l.AcceptUnix()
		if err != nil {
			return
		}
		l.Close()
		m.conn = conn
		close(m.ready)
		m.serve()
	}()
	t.Cleanup(func() {
		l.Close()
		select {
		case <-m.ready:
			m.conn.Close()
		default:
		}
	})
	return m, path
}

func (m *multiOutputCompositor) send(object uint32, opcode uint16, r *wlRequest) {
	<-m.ready
	if r == nil {
		r = new(wlRequest)
	}
	var oob []byte
	if len(r.fds) > 0 {
		oob = syscall.UnixRights(r.fds...)
	}
	m.conn.WriteMsgUnix(encodeMessage(object, opcode, r.b), oob, nil)
	for _, fd := range r.fds {
		syscall.Close(fd)
	}
}

func (m *multiOutputCompositor) serve() {
	var buf []byte
	var fds []int
	data := make([]byte, 65536)
	oob := make([]byte, syscall.CmsgSpace(28*4))
	for {
		n, oobn, _, _, err := m.conn.ReadMsgUnix(data, oob)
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
			m.handle(object, opcode, &wlEvent{b: buf[8:size], fds: &fds})
			buf = buf[size:]
		}
		if err != nil || n == 0 {
			return
		}
	}
}

func (m *multiOutputCompositor) handle(object uint32, op uint16, e *wlEvent) {
	m.mu.Lock()
	iface := m.objs[object]
	m.mu.Unlock()
	set := func(id uint32, iface string) {
		m.mu.Lock()
		m.objs[id] = iface
		m.mu.Unlock()
	}
	switch iface {
	case "wl_display":
		switch op {
		case 0: // sync
			cb := e.uint()
			m.send(cb, 0, new(wlRequest).uint(0))
			m.send(1, 1, new(wlRequest).uint(cb))
		case 1: // get_registry
			reg := e.uint()
			set(reg, "wl_registry")
			for i, g := range m.globals {
				ver := uint32(1)
				switch g {
				case "wl_output":
					ver = 4
				case "zwlr_virtual_pointer_manager_v1":
					ver = 2
				case "zwlr_screencopy_manager_v1":
					ver = 3
				}
				m.send(reg, 0, new(wlRequest).uint(uint32(i+1)).str(g).uint(ver))
			}
		}
	case "wl_registry":
		if op == 0 { // bind
			name, nameStr, _, id := e.uint(), e.str(), e.uint(), e.uint()
			set(id, nameStr)
			if nameStr == "wl_output" {
				idx := int(name) - 1
				spec := m.outputs[idx]
				m.mu.Lock()
				m.outByObj[id] = spec
				m.mu.Unlock()
				m.send(id, 0, new(wlRequest).int(spec.x).int(spec.y).int(0).int(0).int(0).str("make").str("model").int(0))
				m.send(id, 1, new(wlRequest).uint(1).int(spec.width).int(spec.height).int(60000))
				m.send(id, 4, new(wlRequest).str(spec.name))
				m.send(id, 2, nil)
			}
		}
	case "wl_shm":
		if op == 0 { // create_pool
			id, fd, size := e.uint(), e.fd(), e.int()
			mem, err := syscall.Mmap(fd, 0, int(size), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
			syscall.Close(fd)
			if err != nil {
				m.t.Errorf("mmap pool: %v", err)
				return
			}
			set(id, "wl_shm_pool")
			m.mu.Lock()
			m.pools[id] = mem
			m.mu.Unlock()
		}
	case "wl_shm_pool":
		switch op {
		case 0: // create_buffer
			id, offset, _, h, stride, _ := e.uint(), e.int(), e.int(), e.int(), e.int(), e.uint()
			set(id, "wl_buffer")
			m.mu.Lock()
			m.buffers[id] = m.pools[object][offset : offset+h*stride]
			m.stride[id] = stride
			m.mu.Unlock()
		case 1: // destroy
			m.mu.Lock()
			if mem := m.pools[object]; mem != nil {
				syscall.Munmap(mem)
				delete(m.pools, object)
			}
			m.mu.Unlock()
		}
	case "zwlr_screencopy_manager_v1":
		if op == 0 { // capture_output
			frame, _, outID := e.uint(), e.int(), e.uint()
			set(frame, "zwlr_screencopy_frame_v1")
			m.mu.Lock()
			spec := m.outByObj[outID]
			m.frameSpec[frame] = spec
			m.mu.Unlock()
			stride := spec.width * 4
			m.send(frame, 0, new(wlRequest).uint(shmXRGB8888).uint(uint32(spec.width)).uint(uint32(spec.height)).uint(uint32(stride)))
			m.send(frame, 6, nil) // buffer_done
		}
	case "zwlr_screencopy_frame_v1":
		if op == 0 || op == 2 { // copy, copy_with_damage
			bufID := e.uint()
			m.mu.Lock()
			spec := m.frameSpec[object]
			buf := m.buffers[bufID]
			stride := m.stride[bufID]
			m.frames++
			frameNum := byte(m.frames)
			for y := int32(0); y < spec.height; y++ {
				for x := int32(0); x < spec.width; x++ {
					i := y*stride + x*4
					buf[i], buf[i+1], buf[i+2], buf[i+3] = byte(x), byte(y), frameNum, 0
				}
			}
			m.mu.Unlock()
			m.send(object, 1, new(wlRequest).uint(0)) // flags
			m.send(object, 2, new(wlRequest).uint(0).uint(0).uint(0))
		}
	case "zwlr_virtual_pointer_manager_v1":
		if op == 2 { // create_virtual_pointer_with_output
			_, outID, ptrID := e.uint(), e.uint(), e.uint()
			set(ptrID, "zwlr_virtual_pointer_v1")
			m.mu.Lock()
			m.pointerOut[ptrID] = outID
			m.pointerOrder = append(m.pointerOrder, ptrID)
			m.mu.Unlock()
		}
	case "zwlr_virtual_pointer_v1":
		switch op {
		case 2: // button
			e.uint()
			b := [2]uint32{e.uint(), e.uint()}
			m.mu.Lock()
			m.buttons = append(m.buttons, b)
			m.mu.Unlock()
		case 8: // destroy
			m.mu.Lock()
			m.destroyedPtrs = append(m.destroyedPtrs, object)
			m.mu.Unlock()
		}
	case "zwp_virtual_keyboard_manager_v1":
		if op == 0 {
			e.uint()
			set(e.uint(), "zwp_virtual_keyboard_v1")
		}
	case "zwp_virtual_keyboard_v1":
		if op == 0 { // keymap
			_, fd, _ := e.uint(), e.fd(), e.uint()
			syscall.Close(fd)
		}
	}
}

func TestWaylandMultiMonitorSwitch(t *testing.T) {
	outputs := []fakeOutputSpec{
		{name: "DP-1", x: 0, y: 0, width: 8, height: 6},
		{name: "HDMI-A-1", x: 8, y: 0, width: 12, height: 10},
	}
	f, path := newMultiOutputCompositor(t, outputs)
	w, err := DialWayland(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	mons := w.Monitors()
	if len(mons) != 2 {
		t.Fatalf("got %d monitors, want 2: %+v", len(mons), mons)
	}
	if mons[0].Name != "DP-1" || !mons[0].Primary || !mons[0].Active || mons[0].Width != 8 || mons[0].Height != 6 {
		t.Fatalf("unexpected DP-1: %+v", mons[0])
	}
	if mons[1].Name != "HDMI-A-1" || mons[1].Primary || mons[1].Active || mons[1].Width != 12 || mons[1].Height != 10 {
		t.Fatalf("unexpected HDMI-A-1: %+v", mons[1])
	}
	if width, height := w.Size(); width != 8 || height != 6 {
		t.Fatalf("initial Size() = (%d, %d), want (8, 6)", width, height)
	}

	// Switch to HDMI-A-1.
	must(t, w.SelectMonitor("HDMI-A-1"))
	if width, height := w.Size(); width != 12 || height != 10 {
		t.Fatalf("after switch Size() = (%d, %d), want (12, 10)", width, height)
	}
	pixels, err := w.Capture()
	if err != nil {
		t.Fatal(err)
	}
	if len(pixels) != 12*10*4 {
		t.Fatalf("Capture() returned %d bytes, want %d", len(pixels), 12*10*4)
	}
	mons = w.Monitors()
	if mons[0].Active || !mons[1].Active {
		t.Fatalf("Active flags wrong after switch: %+v", mons)
	}

	// Selecting the already active monitor is a no-op.
	must(t, w.SelectMonitor("HDMI-A-1"))
	must(t, w.c.roundTrip(time.Second))

	f.mu.Lock()
	ptrCount := len(f.pointerOrder)
	firstPtr := f.pointerOrder[0]
	destroyed := append([]uint32(nil), f.destroyedPtrs...)
	buttons := append([][2]uint32(nil), f.buttons...)
	f.mu.Unlock()
	if ptrCount != 2 {
		t.Fatalf("created %d virtual pointers, want 2", ptrCount)
	}
	if len(destroyed) != 1 || destroyed[0] != firstPtr {
		t.Fatalf("destroyed pointers = %v, want [%d]", destroyed, firstPtr)
	}
	if len(buttons) != 0 {
		t.Fatalf("unexpected button events on pointer destroy: %v", buttons)
	}

	// Unknown monitor returns an error listing available names and leaves Capture working.
	err = w.SelectMonitor("NOPE")
	if err == nil || !strings.Contains(err.Error(), "DP-1") || !strings.Contains(err.Error(), "HDMI-A-1") {
		t.Fatalf("SelectMonitor(NOPE) err = %v", err)
	}
	pixels, err = w.Capture()
	if err != nil {
		t.Fatalf("Capture() failed after rejected SelectMonitor: %v", err)
	}
	if len(pixels) != 12*10*4 {
		t.Fatalf("Capture() after rejected switch returned %d bytes, want %d", len(pixels), 12*10*4)
	}

	// Concurrent reads/moves/captures/switches must be race-free.
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_, _ = w.Size()
				_ = w.Monitors()
				_ = w.Move(2, 2)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_, _ = w.Capture()
			}
		}
	}()
	must(t, w.SelectMonitor("DP-1"))
	must(t, w.SelectMonitor("HDMI-A-1"))
	close(done)
	wg.Wait()
}
