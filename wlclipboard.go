//go:build linux

package main

// The Wayland clipboard through a data-control protocol
// (ext-data-control-v1, or zwlr_data_control_v1 where the compositor has
// only that one): the two share their requests and events. Carries text,
// PNG images and local file lists in both directions; never logged.

import (
	"bytes"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// textTypes are the MIME types of text, the one asked for first first.
var textTypes = []string{"text/plain;charset=utf-8", "UTF8_STRING", "text/plain", "TEXT", "STRING"}
var fileTypes = []string{"text/uri-list", "x-special/gnome-copied-files"}
var imageTypes = []string{"image/png"}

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
	kind    clipKind
	data    []byte   // UTF-8 text, PNG bytes, or newline-joined file paths
	files   []string // offered file paths when kind == clipFiles
	gone    bool     // the device was taken away (finished)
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

func (cb *WlClipboard) offerSource(mimes []string, kind clipKind, data []byte, files []string) error {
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
			mime := e.str()
			fd := e.fd()
			if fd < 0 {
				return
			}
			cb.mu.Lock()
			var body []byte
			if cb.source == source {
				switch cb.kind {
				case clipText:
					if mime == "STRING" {
						body = toLatin1(cb.data)
					} else {
						body = cb.data
					}
				case clipImage:
					if mime == "image/png" {
						body = cb.data
					}
				case clipFiles:
					switch mime {
					case "text/uri-list":
						body = formatURIList(cb.files)
					case "x-special/gnome-copied-files":
						body = formatGnomeCopiedFiles(cb.files)
					case "STRING":
						body = toLatin1(cb.data)
					default:
						body = cb.data
					}
				}
			}
			cb.mu.Unlock()
			go writeBytesAndClose(fd, body)
		case 1: // cancelled: another selection took over
			cb.mu.Lock()
			if cb.source == source {
				cb.source, cb.kind, cb.data, cb.files = 0, clipNone, nil, nil
			}
			cb.mu.Unlock()
			cb.c.send(source, 1, nil) // destroy
		}
	})
	if err := cb.c.send(cb.manager, 0, new(wlRequest).uint(source)); err != nil { // create_data_source
		return err
	}
	for _, mime := range mimes {
		if err := cb.c.send(source, 0, new(wlRequest).str(mime)); err != nil {
			return err
		}
	}
	// The source we offered before gets cancelled, and goes then.
	cb.mu.Lock()
	cb.source, cb.kind, cb.data, cb.files = source, kind, data, files
	cb.mu.Unlock()
	if err := cb.c.send(cb.device, 0, new(wlRequest).uint(source)); err != nil { // set_selection
		return err
	}
	// Once the compositor has it, a paste on the remote finds it.
	return cb.c.roundTrip(cb.timeout)
}

func writeBytesAndClose(fd int, body []byte) {
	f := os.NewFile(uintptr(fd), "clipboard")
	defer f.Close()
	if len(body) > 0 {
		f.Write(body)
	}
}

// SetText makes text the seat's selection, offered until another program
// copies something or the session ends.
func (cb *WlClipboard) SetText(text string) error {
	if len(text) > maxClipboard {
		return errClipboardTooBig
	}
	data := []byte(strings.ReplaceAll(text, "\r\n", "\n"))
	return cb.offerSource(textTypes, clipText, data, nil)
}

// SetImage makes a PNG image the seat's selection.
func (cb *WlClipboard) SetImage(pngData []byte) error {
	if err := validatePNG(pngData); err != nil {
		return err
	}
	return cb.offerSource(imageTypes, clipImage, bytes.Clone(pngData), nil)
}

// SetFiles makes local file paths the seat's selection.
func (cb *WlClipboard) SetFiles(paths []string) error {
	var clean []string
	for _, p := range paths {
		if p != "" {
			clean = append(clean, p)
		}
	}
	if len(clean) == 0 {
		return errors.New("no files to place on the clipboard")
	}
	mimes := append(slices.Clone(fileTypes), textTypes...)
	return cb.offerSource(mimes, clipFiles, []byte(strings.Join(clean, "\n")), slices.Clone(clean))
}

func (cb *WlClipboard) readOffer(wantMimes []string, limit int, tooBigErr error) (mime string, data []byte, err error) {
	cb.mu.Lock()
	offer, types, gone := cb.current, cb.offers[cb.current], cb.gone
	cb.mu.Unlock()
	if gone {
		return "", nil, errors.New("the compositor took the clipboard away")
	}
	for _, want := range wantMimes {
		for _, t := range types {
			if t == want {
				mime = want
				break
			}
		}
		if mime != "" {
			break
		}
	}
	if offer == 0 || mime == "" {
		return "", nil, nil
	}
	var p [2]int
	if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC); err != nil {
		return "", nil, err
	}
	err = cb.c.send(offer, 0, new(wlRequest).str(mime).fd(p[1])) // receive
	syscall.Close(p[1])
	if err != nil {
		syscall.Close(p[0])
		return "", nil, err
	}
	syscall.SetNonblock(p[0], true)
	r := os.NewFile(uintptr(p[0]), "clipboard")
	defer r.Close()
	r.SetReadDeadline(time.Now().Add(cb.timeout))
	data, err = io.ReadAll(io.LimitReader(r, int64(limit)+1))
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return "", nil, errClipboardTimeout
	case err != nil:
		return "", nil, err
	case len(data) > limit:
		return "", nil, tooBigErr
	}
	return mime, data, nil
}

// Text returns the selection's text: our own while we hold it, else what
// its owner writes into a pipe, "" when the selection is empty or not text.
func (cb *WlClipboard) Text() (string, error) {
	cb.mu.Lock()
	if cb.source != 0 {
		var text string
		if cb.kind == clipText {
			text = string(cb.data)
		}
		cb.mu.Unlock()
		return text, nil
	}
	cb.mu.Unlock()
	mime, data, err := cb.readOffer(textTypes, maxClipboard, errClipboardTooBig)
	if err != nil || mime == "" {
		return "", err
	}
	text := string(data)
	if mime == "STRING" {
		text = fromLatin1(data)
	}
	return strings.ToValidUTF8(text, "\uFFFD"), nil
}

// Image returns the selection's PNG image, or nil when it holds none.
func (cb *WlClipboard) Image() ([]byte, error) {
	cb.mu.Lock()
	if cb.source != 0 {
		var img []byte
		if cb.kind == clipImage {
			img = bytes.Clone(cb.data)
		}
		cb.mu.Unlock()
		return img, nil
	}
	cb.mu.Unlock()
	mime, data, err := cb.readOffer(imageTypes, maxClipboardImage, errImageTooBig)
	if err != nil || mime == "" || len(data) == 0 {
		return nil, err
	}
	if err := validatePNG(data); err != nil {
		return nil, nil
	}
	return data, nil
}

// Files returns existing regular file paths from the selection, or nil when
// it holds none.
func (cb *WlClipboard) Files() ([]string, error) {
	cb.mu.Lock()
	if cb.source != 0 {
		var files []string
		if cb.kind == clipFiles {
			files = filterRegularFiles(cb.files)
		}
		cb.mu.Unlock()
		return files, nil
	}
	cb.mu.Unlock()
	mime, data, err := cb.readOffer(fileTypes, maxClipboard, errClipboardTooBig)
	if err != nil || mime == "" || len(data) == 0 {
		return nil, err
	}
	return filterRegularFiles(parseURIList(data)), nil
}

var (
	_ Clipboard      = (*WlClipboard)(nil)
	_ ImageClipboard = (*WlClipboard)(nil)
	_ FileClipboard  = (*WlClipboard)(nil)
)
