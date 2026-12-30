package main

// The viewer's web side. Every request must name a loopback host (no DNS
// rebinding), every page but the key exchange needs the session cookie,
// and mutating requests must be same-origin, so a web page elsewhere on
// the machine cannot watch or drive the screen.

import (
	"bytes"
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/binary"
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
	// minFrameGap caps the active frame rate (~30 fps for delta tiles).
	minFrameGap = 33 * time.Millisecond
	// After idleAfter captures in a row showed nothing new, the screen is
	// read twice a second until it changes or input comes.
	idleFrameGap = 500 * time.Millisecond
	idleAfter    = 12
	jpegQuality  = qualityBalanced
	maxEvents    = 400
)

type Server struct {
	key        string
	screen     Screen
	clip       Clipboard // nil when the host has none
	poke       chan struct{}
	receiveDir string // override in tests; empty uses defaultReceiveDir()
	downloads  *fileRegistry

	mu           sync.Mutex
	cond         *sync.Cond
	frame        []byte // latest full MJPEG frame (/stream)
	version      uint64
	deltaFrame   []byte // latest ROV1 dirty-tile frame (/delta)
	deltaVersion uint64
	deltaIsKey   bool
	needKeyframe bool
	quality      int
	viewers      int // total active viewers (MJPEG + delta)
	mjpegViewers int
	deltaViewers int
	lastErr      string
}

func NewServer(key string, screen Screen, clip Clipboard) *Server {
	s := &Server{
		key:       key,
		screen:    screen,
		clip:      clip,
		poke:      make(chan struct{}, 1),
		downloads: newFileRegistry(maxDownloadTokens),
		quality:   jpegQuality,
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

func (s *Server) requestKeyframe() {
	s.mu.Lock()
	s.needKeyframe = true
	s.mu.Unlock()
	select {
	case s.poke <- struct{}{}:
	default:
	}
	s.cond.Broadcast()
}

// captureLoop grabs the screen while someone watches. Delta viewers receive
// 64x64 dirty-tile ROV1 frames (zero allocs when unchanged); MJPEG /stream
// viewers receive full JPEGs only when at least one /stream client is active.
func (s *Server) captureLoop() {
	var lastSum uint32
	hasSum := false
	unchanged := 0
	enc := NewTileEncoder(jpegQuality)
	for {
		s.mu.Lock()
		for s.viewers == 0 {
			s.cond.Wait()
		}
		wantDelta := s.deltaViewers > 0
		wantMJPEG := s.mjpegViewers > 0
		needKey := s.needKeyframe
		quality := s.quality
		if needKey {
			s.needKeyframe = false
		}
		s.mu.Unlock()

		if needKey {
			enc.Reset()
		}
		enc.SetQuality(quality)

		started := time.Now()
		pixels, err := s.screen.Capture()
		changed := false
		if err == nil {
			w, h := s.screen.Size()
			if wantDelta {
				df, dirty, _, derr := enc.Encode(pixels, w, h)
				if derr != nil {
					err = derr
				} else if dirty > 0 && len(df) > 0 {
					changed = true
					isKey := len(df) > 4 && df[4]&tileFlagKeyframe != 0
					s.publishDelta(df, isKey)
				}
			}
			if err == nil && (wantMJPEG || !wantDelta) {
				if sum := crc32.ChecksumIEEE(pixels); !hasSum || sum != lastSum || (wantMJPEG && s.current() == nil) || needKey {
					if wantMJPEG {
						var encoded []byte
						if encoded, err = encodeJPEG(pixels, w, h, quality); err == nil {
							lastSum, hasSum = sum, true
							changed = true
							s.publish(encoded, "")
						}
					} else {
						lastSum, hasSum = sum, true
						changed = true
					}
				}
			}
		}
		if changed {
			unchanged = 0
		} else if err == nil {
			unchanged++
		}
		if err != nil {
			if needKey {
				s.mu.Lock()
				s.needKeyframe = true
				s.mu.Unlock()
			}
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

func (s *Server) publishDelta(frame []byte, isKey bool) {
	s.mu.Lock()
	s.deltaFrame = frame
	s.deltaVersion++
	s.deltaIsKey = isKey
	s.lastErr = ""
	s.mu.Unlock()
	s.cond.Broadcast()
}

// encodeJPEG turns BGRX pixels into a JPEG.
func encodeJPEG(bgrx []byte, w, h, quality int) ([]byte, error) {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	pix := img.Pix
	for i := 0; i+3 < len(bgrx) && i+3 < len(pix); i += 4 {
		pix[i], pix[i+1], pix[i+2], pix[i+3] = bgrx[i+2], bgrx[i+1], bgrx[i], 0xff
	}
	var out bytes.Buffer
	err := jpeg.Encode(&out, img, &jpeg.Options{Quality: normalizeQuality(quality)})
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

func (s *Server) monitorsList() []Monitor {
	if mm, ok := s.screen.(MultiMonitor); ok {
		return mm.Monitors()
	}
	return nil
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
		q := qualityName(s.quality)
		s.mu.Unlock()
		_, hasImage := s.clip.(ImageClipboard)
		_, hasFiles := s.clip.(FileClipboard)
		monitors := s.monitorsList()
		h.Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"width":          width,
			"height":         height,
			"error":          errText,
			"clipboard":      s.clip != nil,
			"clipboardImage": hasImage,
			"clipboardFiles": hasFiles,
			"files":          true,
			"delta":          true,
			"quality":        q,
			"monitors":       monitors,
			"os":             runtime.GOOS,
		})
	case r.URL.Path == "/delta" && r.Method == http.MethodGet:
		s.streamDelta(w, r)
	case r.URL.Path == "/stream" && r.Method == http.MethodGet:
		s.stream(w, r)
	case r.URL.Path == "/monitors" && r.Method == http.MethodGet:
		h.Set("Content-Type", "application/json")
		monitors := s.monitorsList()
		if monitors == nil {
			monitors = []Monitor{}
		}
		json.NewEncoder(w).Encode(map[string]any{"monitors": monitors})
	case r.URL.Path == "/monitor" && r.Method == http.MethodPost:
		s.selectMonitor(w, r)
	case r.URL.Path == "/quality" && r.Method == http.MethodPost:
		s.setQuality(w, r)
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

// streamDelta sends length-prefixed ROV1 dirty-tile frames ([uint32 BE len][payload]).
// Every new client (and any slow client that misses a delta) receives a full
// keyframe first so the canvas stays exact without per-client queues.
func (s *Server) streamDelta(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	s.mu.Lock()
	s.viewers++
	s.deltaViewers++
	s.needKeyframe = true
	seen := s.deltaVersion
	s.mu.Unlock()
	select {
	case s.poke <- struct{}{}:
	default:
	}
	s.cond.Broadcast()
	defer func() {
		s.mu.Lock()
		s.viewers--
		s.deltaViewers--
		s.mu.Unlock()
	}()
	stop := context.AfterFunc(r.Context(), func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stop()

	needKey := true
	var lenHdr [4]byte
	for {
		s.mu.Lock()
		for s.deltaVersion == seen && r.Context().Err() == nil {
			s.cond.Wait()
		}
		if r.Context().Err() != nil {
			s.mu.Unlock()
			return
		}
		frame := s.deltaFrame
		ver := s.deltaVersion
		isKey := s.deltaIsKey
		if needKey && !isKey {
			// Wait for the requested keyframe; poke again in case another client cleared it.
			seen = ver
			s.needKeyframe = true
			s.mu.Unlock()
			select {
			case s.poke <- struct{}{}:
			default:
			}
			continue
		}
		if !needKey && ver > seen+1 && !isKey {
			// Missed one or more intermediate deltas: request a clean keyframe.
			seen = ver
			needKey = true
			s.needKeyframe = true
			s.mu.Unlock()
			select {
			case s.poke <- struct{}{}:
			default:
			}
			continue
		}
		s.mu.Unlock()
		seen = ver
		if len(frame) == 0 {
			continue
		}
		needKey = false
		binary.BigEndian.PutUint32(lenHdr[:], uint32(len(frame)))
		if _, err := w.Write(lenHdr[:]); err != nil {
			return
		}
		if _, err := w.Write(frame); err != nil {
			return
		}
		flusher.Flush()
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
	s.mjpegViewers++
	s.needKeyframe = true
	seen := s.version
	s.mu.Unlock()
	select {
	case s.poke <- struct{}{}:
	default:
	}
	s.cond.Broadcast()
	defer func() {
		s.mu.Lock()
		s.viewers--
		s.mjpegViewers--
		s.mu.Unlock()
	}()
	stop := context.AfterFunc(r.Context(), func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stop()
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

func (s *Server) selectMonitor(w http.ResponseWriter, r *http.Request) {
	mm, ok := s.screen.(MultiMonitor)
	if !ok {
		http.Error(w, "this host does not support switching monitors", http.StatusNotImplemented)
		return
	}
	if !jsonOnly(w, r) {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil || strings.TrimSpace(body.Name) == "" {
		http.Error(w, `send {"name": "..."}`, http.StatusBadRequest)
		return
	}
	if err := mm.SelectMonitor(body.Name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.requestKeyframe()
	width, height := s.screen.Size()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"width":    width,
		"height":   height,
		"monitors": mm.Monitors(),
	})
}

func (s *Server) setQuality(w http.ResponseWriter, r *http.Request) {
	if !jsonOnly(w, r) {
		return
	}
	var body struct {
		Quality string `json:"quality"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&body); err != nil {
		http.Error(w, `send {"quality": "fast"|"balanced"|"crisp"}`, http.StatusBadRequest)
		return
	}
	q, ok := parseQuality(body.Quality)
	if !ok {
		http.Error(w, `quality must be "fast", "balanced" or "crisp"`, http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.quality = q
	s.needKeyframe = true
	s.mu.Unlock()
	select {
	case s.poke <- struct{}{}:
	default:
	}
	s.cond.Broadcast()
	w.WriteHeader(http.StatusNoContent)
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

func hasMediaType(r *http.Request, want string) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mt == want
}

// jsonOnly refuses anything but a JSON body: a page elsewhere cannot send
// one without the browser asking this server first, which it refuses.
func jsonOnly(w http.ResponseWriter, r *http.Request) bool {
	if hasMediaType(r, "application/json") {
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
	if !hasMediaType(r, "image/png") {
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
	entry, ok := s.downloads.Lookup(id)
	if !ok {
		http.Error(w, "unknown or expired file", http.StatusNotFound)
		return
	}
	f, err := os.Open(entry.path)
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
	if !os.SameFile(entry.info, info) {
		http.Error(w, "file is no longer available", http.StatusNotFound)
		return
	}
	if info.Size() > maxUploadFile {
		http.Error(w, errFileTooBig.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	name := sanitizeFilename(filepath.Base(entry.path))
	disp := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	if disp == "" {
		disp = `attachment; filename="file"`
	}
	w.Header().Set("Content-Disposition", disp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, name, info.ModTime(), io.NewSectionReader(f, 0, info.Size()))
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
