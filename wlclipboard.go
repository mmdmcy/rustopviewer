//go:build linux

package main

// The Wayland clipboard through a data-control protocol
// (ext-data-control-v1, or zwlr_data_control_v1 where the compositor has
// only that one): the two share their requests and events. To paste on
// the remote, RustOp Viewer offers the viewer's text as the selection and
// writes it to whichever program asks; to copy from it, it asks the
// selection's owner for text through a pipe. Text only, at most
// maxClipboard bytes either way, never logged.

import (
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// textTypes are the MIME types of text, the one asked for first first.
var textTypes = []string{"text/plain;charset=utf-8", "UTF8_STRING", "text/plain", "TEXT", "STRING"}

// WlClipboard is the selection of a Wayland seat.
type WlClipboard struct {
	c       *wlConn
	manager uint32
	device  uint32
	timeout time.Duration

	mu      sync.Mutex
	offers  map[uint32][]string // offers announced, with their types
	current uint32              // the selection's offer, 0 when empty
	source  uint32              // our own source while it is the selection
	text    string              // its text
	gone    bool                // the device was taken away (finished)
}

// newWlClipboard sets up data control on the host's seat, or says why
// there is none.
func newWlClipboard(w *Wayland) (*WlClipboard, error) {
	if w.seat == 0 {
		return nil, errors.New("the compositor offers no seat")
	}
	g, ok := w.globals["ext_data_control_manager_v1"]
	if !ok {
		if g, ok = w.globals["zwlr_data_control_manager_v1"]; !ok {
			return nil, errors.New("the compositor offers no data-control protocol (ext-data-control-v1 or wlr-data-control-unstable-v1)")
		}
	}
	manager, _, err := w.c.bind(w.reg, g, 1, nil)
	if err != nil {
		return nil, err
	}
	cb := &WlClipboard{c: w.c, manager: manager, timeout: 5 * time.Second, offers: map[uint32][]string{}}
	cb.device = w.c.newID(cb.deviceEvent)
	if err := w.c.send(manager, 1, new(wlRequest).uint(cb.device).uint(w.seat)); err != nil {
		return nil, err
	}
	// The current selection arrives at once.
	if err := w.c.roundTrip(5 * time.Second); err != nil {
		return nil, err
	}
	return cb, nil
}

func (cb *WlClipboard) deviceEvent(op uint16, e *wlEvent) {
	switch op {
	case 0: // data_offer: a new offer object, its types follow
		id := e.uint()
		cb.mu.Lock()
		cb.offers[id] = nil
		cb.mu.Unlock()
		cb.c.handle(id, func(op uint16, e *wlEvent) {
			if op == 0 { // offer: mime_type
				mime := e.str()
				cb.mu.Lock()
				if types, ok := cb.offers[id]; ok {
					cb.offers[id] = append(types, mime)
				}
				cb.mu.Unlock()
			}
		})
	case 1: // selection: offer or null
		id := e.uint()
		cb.mu.Lock()
		old := cb.current
		cb.current = id
		cb.mu.Unlock()
		if old != 0 && old != id {
			cb.dropOffer(old)
		}
	case 2: // finished
		cb.mu.Lock()
		cb.gone = true
		cb.mu.Unlock()
	case 3: // primary_selection: not used; drop it unless it is the selection too
		id := e.uint()
		cb.mu.Lock()
		keep := id == cb.current
		cb.mu.Unlock()
		if id != 0 && !keep {
			cb.dropOffer(id)
		}
	}
}

func (cb *WlClipboard) dropOffer(id uint32) {
	cb.mu.Lock()
	delete(cb.offers, id)
	cb.mu.Unlock()
	cb.c.send(id, 1, nil) // destroy
}

// SetText makes text the seat's selection, offered until another program
// copies something or the session ends.
func (cb *WlClipboard) SetText(text string) error {
	if len(text) > maxClipboard {
		return errClipboardTooBig
	}
	cb.mu.Lock()
	gone := cb.gone
	cb.mu.Unlock()
	if gone {
		return errors.New("the compositor took the clipboard away")
	}
	var source uint32
	source = cb.c.newID(func(op uint16, e *wlEvent) {
		switch op {
		case 0: // send: mime_type, fd
			e.str()
			fd := e.fd()
			if fd < 0 {
				return
			}
			cb.mu.Lock()
			body := cb.text
			if cb.source != source {
				body = ""
			}
			cb.mu.Unlock()
			go writeAndClose(fd, body)
		case 1: // cancelled: another selection took over
			cb.mu.Lock()
			if cb.source == source {
				cb.source, cb.text = 0, ""
			}
			cb.mu.Unlock()
			cb.c.send(source, 1, nil) // destroy
		}
	})
	if err := cb.c.send(cb.manager, 0, new(wlRequest).uint(source)); err != nil { // create_data_source
		return err
	}
	for _, mime := range textTypes {
		if err := cb.c.send(source, 0, new(wlRequest).str(mime)); err != nil {
			return err
		}
	}
	// The source we offered before gets cancelled, and goes then.
	cb.mu.Lock()
	cb.source, cb.text = source, text
	cb.mu.Unlock()
	if err := cb.c.send(cb.device, 0, new(wlRequest).uint(source)); err != nil { // set_selection
		return err
	}
	// Once the compositor has it, a paste on the remote finds it.
	return cb.c.roundTrip(cb.timeout)
}

func writeAndClose(fd int, body string) {
	f := os.NewFile(uintptr(fd), "clipboard")
	defer f.Close()
	io.WriteString(f, body)
}

// Text returns the selection's text: our own while we hold it, else what
// its owner writes into a pipe, "" when the selection is empty or not
// text.
func (cb *WlClipboard) Text() (string, error) {
	cb.mu.Lock()
	if cb.source != 0 {
		text := cb.text
		cb.mu.Unlock()
		return text, nil
	}
	offer, types, gone := cb.current, cb.offers[cb.current], cb.gone
	cb.mu.Unlock()
	if gone {
		return "", errors.New("the compositor took the clipboard away")
	}
	mime := ""
	for _, want := range textTypes {
		for _, t := range types {
			if t == want && mime == "" {
				mime = want
			}
		}
	}
	if offer == 0 || mime == "" {
		return "", nil
	}
	var p [2]int
	if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC); err != nil {
		return "", err
	}
	err := cb.c.send(offer, 0, new(wlRequest).str(mime).fd(p[1])) // receive
	syscall.Close(p[1])
	if err != nil {
		syscall.Close(p[0])
		return "", err
	}
	syscall.SetNonblock(p[0], true)
	r := os.NewFile(uintptr(p[0]), "clipboard")
	defer r.Close()
	r.SetReadDeadline(time.Now().Add(cb.timeout))
	data, err := io.ReadAll(io.LimitReader(r, maxClipboard+1))
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return "", errClipboardTimeout
	case err != nil:
		return "", err
	case len(data) > maxClipboard:
		return "", errClipboardTooBig
	}
	text := string(data)
	if mime == "STRING" {
		text = fromLatin1(data)
	}
	return strings.ToValidUTF8(text, "�"), nil
}
