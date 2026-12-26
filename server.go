package main

// The viewer's web side. Every request must name a loopback host (no DNS
// rebinding), every page but the key exchange needs the session cookie,
// and mutating requests must be same-origin, so a web page elsewhere on
// the machine cannot watch or drive the screen.

import (
	"bytes"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"hash/crc32"
	"image"
	"image/jpeg"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed viewer.html
var viewerHTML []byte

//go:embed viewer.js
var viewerJS []byte

//go:embed viewer.css
var viewerCSS []byte

// Screen is what the server shows and drives: an X11 display, Wayland
// output, Windows desktop, or macOS Screen Sharing (rfb.go).
type Screen interface {
	Size() (int, int)
	Capture() ([]byte, error)
	Move(x, y int) error
	Button(button int, down bool) error
	Key(sym uint32, down, shiftHeld bool) error
}

// Clipboard is the host's clipboard, text at minimum; backends may also
// implement ImageClipboard and FileClipboard.
type Clipboard interface {
	SetText(text string) error
	Text() (string, error)
}

func (x *X11) Size() (int, int) { return x.Width, x.Height }

const (
	cookieName = "rov"
	// minFrameGap caps the frame rate; capture and JPEG encoding of a
	// large screen take most of it anyway.
	minFrameGap = 125 * time.Millisecond
	// After idleAfter captures in a row showed nothing new, the screen is
	// read twice a second until it changes or input comes.
	idleFrameGap = 500 * time.Millisecond
	idleAfter    = 4
	jpegQuality  = 70
	maxEvents    = 400
)

type Server struct {
	key        string
	screen     Screen
	clip       Clipboard // nil when the host has none
	poke       chan struct{}
	receiveDir string // override in tests; empty uses defaultReceiveDir()
	downloads  *fileRegistry

	mu      sync.Mutex
	cond    *sync.Cond
	frame   []byte
	version uint64
	viewers int
	lastErr string
}

func NewServer(key string, screen Screen, clip Clipboard) *Server {
	s := &Server{
		key:       key,
		screen:    screen,
		clip:      clip,
		poke:      make(chan struct{}, 1),
		downloads: newFileRegistry(maxDownloadTokens),
	}
	s.cond = sync.NewCond(&s.mu)
	go s.captureLoop()
	return s
}

func (s *Server) uploadDir() string {
	if s.receiveDir != "" {
		return s.receiveDir
	}
	return defaultReceiveDir()
}

// captureLoop grabs the screen while someone watches, and publishes a new
// JPEG only when the picture changed. A still screen is read twice a
// second; a change or input brings it back to the full rate.
func (s *Server) captureLoop() {
	var lastSum uint32
	unchanged := 0
	for {
		s.mu.Lock()
		for s.viewers == 0 {
			s.cond.Wait()
		}
		s.mu.Unlock()
		started := time.Now()
		pixels, err := s.screen.Capture()
		if err == nil {
			if sum := crc32.ChecksumIEEE(pixels); sum != lastSum || s.current() == nil {
				lastSum, unchanged = sum, 0
				w, h := s.screen.Size()
				var encoded []byte
				if encoded, err = encodeJPEG(pixels, w, h); err == nil {
					s.publish(encoded, "")
				}
			} else {
				unchanged++
			}
		}
		if err != nil {
			s.publish(nil, err.Error())
			time.Sleep(time.Second)
		}
		gap := minFrameGap
		if unchanged >= idleAfter {
			gap = idleFrameGap
		}
		if rest := gap - time.Since(started); rest > 0 {
			select {
			case <-time.After(rest):
			case <-s.poke:
				unchanged = 0
			}
		}
	}
}

func (s *Server) current() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.frame
}

func (s *Server) publish(frame []byte, errText string) {
	s.mu.Lock()
	if frame != nil {
		s.frame = frame
		s.version++
	}
	s.lastErr = errText
	s.mu.Unlock()
	s.cond.Broadcast()
}

// encodeJPEG turns BGRX pixels into a JPEG.
func encodeJPEG(bgrx []byte, w, h int) ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	pix := img.Pix
	for i := 0; i+3 < len(bgrx) && i+3 < len(pix); i += 4 {
		pix[i], pix[i+1], pix[i+2], pix[i+3] = bgrx[i+2], bgrx[i+1], bgrx[i], 0xff
	}
	var out bytes.Buffer
	err := jpeg.Encode(&out, img, &jpeg.Options{Quality: jpegQuality})
	return out.Bytes(), err
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(strings.ToLower(host), "[]")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) authed(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	return err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.key)) == 1
}

// sameOrigin refuses requests a browser marks as coming from another site.
func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" || site == "same-site" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !isLoopbackHost(u.Host) {
			return false
		}
	}
	return true
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	if !isLoopbackHost(r.Host) || !sameOrigin(r) {
		http.Error(w, "refused", http.StatusForbidden)
		return
	}
	if r.URL.Path == "/" && r.URL.Query().Has("k") {
		if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("k")), []byte(s.key)) != 1 {
			http.Error(w, "wrong key", http.StatusForbidden)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.key, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !s.authed(r) {
		http.Error(w, "no key: open the address serve printed (ready key=KEY) through your SSH tunnel", http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/" && r.Method == http.MethodGet:
		h.Set("Content-Type", "text/html; charset=utf-8")
		w.Write(viewerHTML)
	case r.URL.Path == "/viewer.js" && r.Method == http.MethodGet:
		h.Set("Content-Type", "text/javascript; charset=utf-8")
		w.Write(viewerJS)
	case r.URL.Path == "/viewer.css" && r.Method == http.MethodGet:
		h.Set("Content-Type", "text/css; charset=utf-8")
		w.Write(viewerCSS)
	case r.URL.Path == "/info" && r.Method == http.MethodGet:
		width, height := s.screen.Size()
		s.mu.Lock()
		errText := s.lastErr
		s.mu.Unlock()
		_, hasImage := s.clip.(ImageClipboard)
		_, hasFiles := s.clip.(FileClipboard)
		h.Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"width":          width,
			"height":         height,
			"error":          errText,
			"clipboard":      s.clip != nil,
			"clipboardImage": hasImage,
			"clipboardFiles": hasFiles,
			"files":          true,
			"os":             runtime.GOOS,
		})
	case r.URL.Path == "/stream" && r.Method == http.MethodGet:
		s.stream(w, r)
	case r.URL.Path == "/input" && r.Method == http.MethodPost:
		s.input(w, r)
	case r.URL.Path == "/clipboard/set" && r.Method == http.MethodPost:
		s.clipboardSet(w, r)
	case r.URL.Path == "/clipboard/get" && r.Method == http.MethodPost:
		s.clipboardGet(w, r)
	case r.URL.Path == "/clipboard/image" && r.Method == http.MethodPost:
		s.clipboardImageSet(w, r)
	case r.URL.Path == "/clipboard/image/get" && r.Method == http.MethodPost:
		s.clipboardImageGet(w, r)
	case r.URL.Path == "/files/upload" && r.Method == http.MethodPost:
		s.filesUpload(w, r)
	case r.URL.Path == "/files/download" && r.Method == http.MethodGet:
		s.filesDownload(w, r)
	default:
		http.NotFound(w, r)
	}
}

// stream sends frames as multipart JPEG, which an <img> shows directly.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=rovframe")
	s.mu.Lock()
	s.viewers++
	s.mu.Unlock()
	s.cond.Broadcast()
	defer func() {
		s.mu.Lock()
		s.viewers--
		s.mu.Unlock()
	}()
	done := r.Context().Done()
	go func() { <-done; s.cond.Broadcast() }()
	var seen uint64
	for {
		s.mu.Lock()
		for s.version == seen && r.Context().Err() == nil {
			s.cond.Wait()
		}
		frame, version := s.frame, s.version
		s.mu.Unlock()
		if r.Context().Err() != nil {
			return
		}
		seen = version
		if frame == nil {
			continue
		}
		if _, err := io.WriteString(w, "--rovframe\r\nContent-Type: image/jpeg\r\n\r\n"); err != nil {
			return
		}
		if _, err := w.Write(frame); err != nil {
			return
		}
		io.WriteString(w, "\r\n")
		flusher.Flush()
	}
}

type inputEvent struct {
	T     string `json:"t"`
	X     int    `json:"x"`
	Y     int    `json:"y"`
	B     int    `json:"b"`
	DY    int    `json:"dy"`
	K     string `json:"k"`
	Down  bool   `json:"d"`
	Shift bool   `json:"s"`
}

// jsonOnly refuses anything but a JSON body: a page elsewhere cannot send
// one without the browser asking this server first, which it refuses.
func jsonOnly(w http.ResponseWriter, r *http.Request) bool {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return true
	}
	http.Error(w, "JSON only", http.StatusUnsupportedMediaType)
	return false
}

func (s *Server) input(w http.ResponseWriter, r *http.Request) {
	if !jsonOnly(w, r) {
		return
	}
	var events []inputEvent
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&events); err != nil || len(events) > maxEvents {
		http.Error(w, "bad input", http.StatusBadRequest)
		return
	}
	select {
	case s.poke <- struct{}{}:
	default:
	}
	for _, e := range events {
		if err := s.apply(e); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// clipboardSet makes the viewer's text the host's clipboard, so the next
// paste on the host pastes it; clipboardGet hands the host's clipboard
// text (and any copied files or image availability) to the viewer.
func (s *Server) clipboardSet(w http.ResponseWriter, r *http.Request) {
	if !s.clipboardReady(w, r) {
		return
	}
	var body struct {
		Text *string `json:"text"`
	}
	// JSON can spell one byte of text in six ("\u0001").
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 6*maxClipboard+64)).Decode(&body)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge) || err == nil && body.Text != nil && len(*body.Text) > maxClipboard:
		http.Error(w, errClipboardTooBig.Error(), http.StatusRequestEntityTooLarge)
		return
	case err != nil || body.Text == nil:
		http.Error(w, `send {"text": "..."}`, http.StatusBadRequest)
		return
	}
	if err := s.clip.SetText(*body.Text); err != nil {
		clipboardError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) clipboardGet(w http.ResponseWriter, r *http.Request) {
	if !s.clipboardReady(w, r) {
		return
	}
	text, err := s.clip.Text()
	if err != nil {
		clipboardError(w, err)
		return
	}
	resp := struct {
		Text     string     `json:"text"`
		Files    []fileItem `json:"files,omitempty"`
		HasImage bool       `json:"hasImage,omitempty"`
	}{Text: text}

	if fc, ok := s.clip.(FileClipboard); ok {
		if paths, ferr := fc.Files(); ferr == nil && len(paths) > 0 {
			resp.Files = s.downloads.Register(paths)
		}
	}
	if text == "" && len(resp.Files) == 0 {
		if ic, ok := s.clip.(ImageClipboard); ok {
			if img, ierr := ic.Image(); ierr == nil && len(img) > 0 {
				resp.HasImage = true
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) clipboardImageSet(w http.ResponseWriter, r *http.Request) {
	ic, ok := s.clip.(ImageClipboard)
	if !ok {
		http.Error(w, "this host does not support image clipboard", http.StatusNotImplemented)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "image/png") {
		http.Error(w, "PNG only", http.StatusUnsupportedMediaType)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxClipboardImage+1))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge) || len(data) > maxClipboardImage:
		http.Error(w, errImageTooBig.Error(), http.StatusRequestEntityTooLarge)
		return
	case err != nil:
		http.Error(w, "could not read image", http.StatusBadRequest)
		return
	}
	if err := ic.SetImage(data); err != nil {
		clipboardError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) clipboardImageGet(w http.ResponseWriter, r *http.Request) {
	ic, ok := s.clip.(ImageClipboard)
	if !ok {
		http.Error(w, "this host does not support image clipboard", http.StatusNotImplemented)
		return
	}
	if !jsonOnly(w, r) {
		return
	}
	data, err := ic.Image()
	if err != nil {
		clipboardError(w, err)
		return
	}
	if len(data) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(data)
}

// filesUpload streams uploaded files into the host's receive directory
// without overwriting existing files, and puts them on the host clipboard
// when supported so pasting works right away.
func (s *Server) filesUpload(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-ROV-Upload") != "1" {
		http.Error(w, "missing upload header", http.StatusBadRequest)
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "multipart/form-data required", http.StatusUnsupportedMediaType)
		return
	}
	dir := s.uploadDir()
	type uploaded struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	var saved []uploaded
	var paths []string
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			http.Error(w, "bad upload stream", http.StatusBadRequest)
			return
		}
		if part.FileName() == "" {
			part.Close()
			continue
		}
		if len(saved) >= maxUploadFiles {
			part.Close()
			http.Error(w, errTooManyFiles.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		savedPath, finalName, n, saveErr := saveUploadedFile(dir, part.FileName(), part, maxUploadFile)
		part.Close()
		if saveErr != nil {
			if errors.Is(saveErr, errFileTooBig) {
				http.Error(w, saveErr.Error(), http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, saveErr.Error(), http.StatusInternalServerError)
			return
		}
		saved = append(saved, uploaded{Name: finalName, Size: n})
		paths = append(paths, savedPath)
	}
	if len(saved) == 0 {
		http.Error(w, "no files in upload", http.StatusBadRequest)
		return
	}
	clipSet := false
	if r.URL.Query().Get("clipboard") != "0" {
		if fc, ok := s.clip.(FileClipboard); ok {
			if err := fc.SetFiles(paths); err == nil {
				clipSet = true
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"dir":       dir,
		"files":     saved,
		"clipboard": clipSet,
	})
}

// filesDownload serves a single host file previously registered from the
// host clipboard, streaming it as a browser download.
func (s *Server) filesDownload(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	path, ok := s.downloads.Lookup(id)
	if !ok {
		http.Error(w, "unknown or expired file", http.StatusNotFound)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "file is no longer available", http.StatusNotFound)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.Error(w, "not a regular file", http.StatusNotFound)
		return
	}
	name := sanitizeFilename(filepath.Base(path))
	disp := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if disp == "" {
		disp = `attachment; filename="file"`
	}
	w.Header().Set("Content-Disposition", disp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, name, info.ModTime(), f)
}

func (s *Server) clipboardReady(w http.ResponseWriter, r *http.Request) bool {
	if s.clip == nil {
		http.Error(w, "this host has no clipboard RustOp Viewer can use", http.StatusNotImplemented)
		return false
	}
	return jsonOnly(w, r)
}

// clipboardError answers with the error's own words, which never hold the
// clipboard's data.
func clipboardError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, errClipboardTooBig), errors.Is(err, errImageTooBig):
		status = http.StatusRequestEntityTooLarge
	case errors.Is(err, errImageInvalid):
		status = http.StatusBadRequest
	}
	http.Error(w, err.Error(), status)
}

func (s *Server) apply(e inputEvent) error {
	switch e.T {
	case "move":
		return s.screen.Move(e.X, e.Y)
	case "down", "up":
		return s.screen.Button(e.B, e.T == "down")
	case "wheel":
		button := 4
		if e.DY > 0 {
			button = 5
		}
		for i := 0; i < min(abs(e.DY), 10); i++ {
			if err := s.screen.Button(button, true); err != nil {
				return err
			}
			if err := s.screen.Button(button, false); err != nil {
				return err
			}
		}
	case "key":
		if sym, ok := keysym(e.K); ok {
			return s.screen.Key(sym, e.Down, e.Shift)
		}
	}
	return nil
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
