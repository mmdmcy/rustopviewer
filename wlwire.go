//go:build linux

package main

// The Wayland wire protocol on the standard library: messages on a Unix
// socket, file descriptors passed beside them (SCM_RIGHTS). A message is
// the object's id, then its size and opcode in one word, then its
// arguments, each padded to 4 bytes, in the machine's byte order. One
// goroutine reads events and hands each to its object's handler; requests
// go out under a lock from any goroutine.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// ne is the machine's own byte order, which the Wayland wire uses.
var ne = binary.NativeEndian

const (
	wlDisplayID   = 1
	wlMaxMessage  = 4096 // libwayland's limit for one message
	wlServerIDMin = 0xff000000
)

// wlHandler receives one event for an object: its opcode and arguments.
type wlHandler func(opcode uint16, e *wlEvent)

// wlConn is one client connection to a Wayland compositor.
type wlConn struct {
	conn *net.UnixConn

	wmu sync.Mutex // one request at a time on the socket

	mu      sync.Mutex
	objects map[uint32]wlHandler
	nextID  uint32
	freeIDs []uint32
	err     error         // why the connection ended
	done    chan struct{} // closed when it ends
}

// wlRequest builds one request's arguments.
type wlRequest struct {
	b   []byte
	fds []int
}

func (r *wlRequest) uint(v uint32) *wlRequest { r.b = ne.AppendUint32(r.b, v); return r }
func (r *wlRequest) int(v int32) *wlRequest   { return r.uint(uint32(v)) }

// fixed appends a wl_fixed_t: a signed 24.8 number.
func (r *wlRequest) fixed(v float64) *wlRequest { return r.int(int32(math.Round(v * 256))) }

func (r *wlRequest) str(s string) *wlRequest {
	r.uint(uint32(len(s) + 1))
	r.b = append(r.b, s...)
	r.b = append(r.b, 0)
	r.b = append(r.b, make([]byte, pad4(len(s)+1))...)
	return r
}

func (r *wlRequest) array(a []byte) *wlRequest {
	r.uint(uint32(len(a)))
	r.b = append(r.b, a...)
	r.b = append(r.b, make([]byte, pad4(len(a)))...)
	return r
}

// fd passes a file descriptor with the request; it takes no room in the
// message itself.
func (r *wlRequest) fd(fd int) *wlRequest { r.fds = append(r.fds, fd); return r }

// encodeMessage frames a request for an object.
func encodeMessage(object uint32, opcode uint16, args []byte) []byte {
	b := make([]byte, 8, 8+len(args))
	ne.PutUint32(b, object)
	ne.PutUint32(b[4:], uint32(8+len(args))<<16|uint32(opcode))
	return append(b, args...)
}

// wlEvent reads one event's arguments in order. A file descriptor comes
// from the queue of those received beside the messages.
type wlEvent struct {
	b   []byte
	fds *[]int
	err error
}

func (e *wlEvent) take(n int) []byte {
	if e.err != nil {
		return nil
	}
	if len(e.b) < n {
		e.err = errors.New("Wayland event cut short")
		return nil
	}
	v := e.b[:n]
	e.b = e.b[n:]
	return v
}

func (e *wlEvent) uint() uint32 {
	if b := e.take(4); b != nil {
		return ne.Uint32(b)
	}
	return 0
}

func (e *wlEvent) int() int32 { return int32(e.uint()) }

func (e *wlEvent) str() string {
	n := int(e.uint())
	if n == 0 {
		return ""
	}
	b := e.take(n + pad4(n))
	if b == nil {
		return ""
	}
	return string(b[:n-1])
}

func (e *wlEvent) array() []byte {
	n := int(e.uint())
	b := e.take(n + pad4(n))
	if b == nil {
		return nil
	}
	return b[:n]
}

// fd takes the next received file descriptor; the handler owns it.
func (e *wlEvent) fd() int {
	if e.err != nil {
		return -1
	}
	if len(*e.fds) == 0 {
		e.err = errors.New("Wayland event names a file descriptor that did not arrive")
		return -1
	}
	fd := (*e.fds)[0]
	*e.fds = (*e.fds)[1:]
	return fd
}

// dialWayland connects to a compositor's socket and starts reading.
func dialWayland(path string) (*wlConn, error) {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	c := newWlConn(conn)
	go c.readLoop()
	return c, nil
}

func newWlConn(conn *net.UnixConn) *wlConn {
	c := &wlConn{conn: conn, objects: map[uint32]wlHandler{}, nextID: 2, done: make(chan struct{})}
	c.objects[wlDisplayID] = c.displayEvent
	return c
}

// newID reserves an id for a new object and sets its handler (nil: its
// events are read and dropped).
func (c *wlConn) newID(h wlHandler) uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var id uint32
	if n := len(c.freeIDs); n > 0 {
		id, c.freeIDs = c.freeIDs[n-1], c.freeIDs[:n-1]
	} else {
		id = c.nextID
		c.nextID++
	}
	if h == nil {
		h = func(uint16, *wlEvent) {}
	}
	c.objects[id] = h
	return id
}

// handle sets the handler of an object the compositor made (a new_id in
// an event).
func (c *wlConn) handle(id uint32, h wlHandler) {
	c.mu.Lock()
	c.objects[id] = h
	c.mu.Unlock()
}

// send writes one request; its file descriptors travel with it.
func (c *wlConn) send(object uint32, opcode uint16, r *wlRequest) error {
	var args []byte
	var fds []int
	if r != nil {
		args, fds = r.b, r.fds
	}
	msg := encodeMessage(object, opcode, args)
	if len(msg) > wlMaxMessage {
		return fmt.Errorf("Wayland request of %d bytes is too long", len(msg))
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.closedErr(); err != nil {
		return err
	}
	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	_, _, err := c.conn.WriteMsgUnix(msg, oob, nil)
	return err
}

func (c *wlConn) closedErr() error {
	select {
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.err
	default:
		return nil
	}
}

// fail ends the connection with a reason, once.
func (c *wlConn) fail(err error) {
	c.mu.Lock()
	select {
	case <-c.done:
		c.mu.Unlock()
		return
	default:
	}
	c.err = err
	close(c.done)
	c.mu.Unlock()
	c.conn.Close()
}

// Close ends the connection.
func (c *wlConn) Close() error {
	c.fail(errors.New("the Wayland connection is closed"))
	return nil
}

func (c *wlConn) displayEvent(opcode uint16, e *wlEvent) {
	switch opcode {
	case 0: // error: object_id, code, message
		object, code, message := e.uint(), e.uint(), e.str()
		c.fail(fmt.Errorf("the compositor ended the connection: error %d on object %d: %s", code, object, message))
	case 1: // delete_id
		id := e.uint()
		c.mu.Lock()
		if _, ok := c.objects[id]; ok && id < wlServerIDMin {
			delete(c.objects, id)
			c.freeIDs = append(c.freeIDs, id)
		}
		c.mu.Unlock()
	}
}

// readLoop reads events until the connection ends: messages into a
// buffer, file descriptors into a queue, each whole message to its
// object's handler.
func (c *wlConn) readLoop() {
	var buf []byte
	var fds []int
	data := make([]byte, 64<<10)
	oob := make([]byte, syscall.CmsgSpace(28*4))
	defer func() {
		for _, fd := range fds {
			syscall.Close(fd)
		}
	}()
	for {
		n, oobn, _, _, err := c.conn.ReadMsgUnix(data, oob)
		if oobn > 0 {
			if msgs, perr := syscall.ParseSocketControlMessage(oob[:oobn]); perr == nil {
				for i := range msgs {
					if got, rerr := syscall.ParseUnixRights(&msgs[i]); rerr == nil {
						fds = append(fds, got...)
					}
				}
			}
		}
		if n > 0 {
			buf = append(buf, data[:n]...)
		}
		for len(buf) >= 8 {
			size := int(ne.Uint32(buf[4:]) >> 16)
			if size < 8 {
				c.fail(errors.New("the compositor sent a malformed message"))
				return
			}
			if len(buf) < size {
				break
			}
			object := ne.Uint32(buf)
			opcode := uint16(ne.Uint32(buf[4:]))
			c.mu.Lock()
			h := c.objects[object]
			c.mu.Unlock()
			if h != nil {
				e := &wlEvent{b: buf[8:size:size], fds: &fds}
				h(opcode, e)
			}
			buf = buf[size:]
		}
		if len(buf) == 0 {
			buf = buf[:0:0]
		}
		if err != nil {
			c.fail(fmt.Errorf("the Wayland connection ended: %w", err))
			return
		}
		if n == 0 && oobn == 0 {
			c.fail(errors.New("the compositor closed the connection"))
			return
		}
	}
}

// roundTrip waits until the compositor has handled every request sent so
// far (wl_display.sync), and with it sent their events.
func (c *wlConn) roundTrip(timeout time.Duration) error {
	got := make(chan struct{})
	var once sync.Once
	cb := c.newID(func(op uint16, e *wlEvent) {
		if op == 0 {
			once.Do(func() { close(got) })
		}
	})
	if err := c.send(wlDisplayID, 0, new(wlRequest).uint(cb)); err != nil {
		return err
	}
	select {
	case <-got:
		return nil
	case <-c.done:
		return c.closedErr()
	case <-time.After(timeout):
		return errors.New("the compositor did not answer in time")
	}
}

// wlGlobal is one global the registry announced.
type wlGlobal struct {
	name    uint32
	iface   string
	version uint32
}

// registry lists the compositor's globals.
func (c *wlConn) registry() (uint32, []wlGlobal, error) {
	var mu sync.Mutex
	var globals []wlGlobal
	reg := c.newID(func(op uint16, e *wlEvent) {
		if op == 0 {
			g := wlGlobal{name: e.uint(), iface: e.str(), version: e.uint()}
			if e.err == nil {
				mu.Lock()
				globals = append(globals, g)
				mu.Unlock()
			}
		}
	})
	if err := c.send(wlDisplayID, 1, new(wlRequest).uint(reg)); err != nil {
		return 0, nil, err
	}
	if err := c.roundTrip(5 * time.Second); err != nil {
		return 0, nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	return reg, append([]wlGlobal(nil), globals...), nil
}

// bind makes a client object for a global, at the lower of its version
// and the one this client speaks.
func (c *wlConn) bind(reg uint32, g wlGlobal, version uint32, h wlHandler) (uint32, uint32, error) {
	version = min(version, g.version)
	id := c.newID(h)
	err := c.send(reg, 0, new(wlRequest).uint(g.name).str(g.iface).uint(version).uint(id))
	return id, version, err
}

// memfdNumbers are memfd_create's system call numbers; Go's syscall
// package lacks some.
var memfdNumbers = map[string]uintptr{"amd64": 319, "386": 356, "arm": 385, "arm64": 279, "riscv64": 279, "loong64": 279, "ppc64le": 360, "s390x": 350}

// sharedFile makes an anonymous file of size bytes for the compositor to
// map: a memfd, or an unlinked file in the runtime folder.
func sharedFile(size int) (*os.File, error) {
	var f *os.File
	if nr, ok := memfdNumbers[runtime.GOARCH]; ok {
		name := []byte("rustopviewer\x00")
		fd, _, errno := syscall.Syscall(nr, uintptr(unsafe.Pointer(&name[0])), 1 /* MFD_CLOEXEC */, 0)
		if errno == 0 {
			f = os.NewFile(fd, "memfd")
		}
	}
	if f == nil {
		tmp, err := os.CreateTemp(runtimeDir(), "rustopviewer-*")
		if err != nil {
			return nil, err
		}
		os.Remove(tmp.Name())
		f = tmp
	}
	if err := f.Truncate(int64(size)); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// runtimeDir is $XDG_RUNTIME_DIR, or /run/user/UID where a session without
// it (some SSH logins) would find it.
func runtimeDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return d
	}
	return fmt.Sprintf("/run/user/%d", os.Getuid())
}
