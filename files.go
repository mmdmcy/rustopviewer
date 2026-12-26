package main

// File transfer staging, clipboard URI/HDROP conversions, PNG validation
// and the session download registry. Standard library only.

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	// maxClipboardImage is the largest PNG image carried on the clipboard.
	maxClipboardImage = 16 << 20
	// maxUploadFile is the largest single file accepted by /files/upload.
	maxUploadFile = 256 << 20
	// maxUploadFiles caps the number of files in a single upload request.
	maxUploadFiles = 32
	// maxDownloadTokens bounds the in-memory download registry per session.
	maxDownloadTokens = 128
	// maxImageDimension caps decoded image width and height against PNG bombs.
	maxImageDimension = 16384
)

var (
	errImageTooBig  = errors.New("the clipboard holds an image larger than 16 MB; RustOp Viewer carries up to 16 MB")
	errImageInvalid = errors.New("not a valid PNG image")
	errFileTooBig   = errors.New("file is larger than 256 MB; RustOp Viewer carries up to 256 MB per file")
	errTooManyFiles = errors.New("too many files in one upload (limit 32)")
)

// ImageClipboard is implemented by clipboards that can carry PNG images.
type ImageClipboard interface {
	SetImage(pngData []byte) error
	Image() ([]byte, error)
}

// FileClipboard is implemented by clipboards that can carry local file paths.
type FileClipboard interface {
	SetFiles(paths []string) error
	Files() ([]string, error)
}

// fileItem describes a host file offered for download through the viewer.
type fileItem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// validatePNG checks that data is a non-empty PNG within size and dimension limits.
func validatePNG(data []byte) error {
	if len(data) == 0 {
		return errImageInvalid
	}
	if len(data) > maxClipboardImage {
		return errImageTooBig
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return errImageInvalid
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxImageDimension || cfg.Height > maxImageDimension {
		return errImageInvalid
	}
	return nil
}

// sanitizeFilename strips directories, control characters and invalid names,
// returning a safe single filename component.
func sanitizeFilename(raw string) string {
	// Normalize Windows separators too so a client path never survives.
	s := strings.ReplaceAll(raw, "\\", "/")
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		s = s[i+1:]
	}
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			continue
		}
		b.WriteRune(r)
	}
	s = strings.TrimSpace(b.String())
	s = strings.TrimRight(s, ". ")
	if s == "" || s == "." || s == ".." {
		return "file"
	}
	if len(s) > 200 {
		ext := filepath.Ext(s)
		if len(ext) > 20 {
			ext = ""
		}
		stem := trimUTF8(s[:len(s)-len(ext)], 200-len(ext))
		if stem == "" {
			stem = "file"
		}
		s = stem + ext
	}
	return s
}

func trimUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// defaultReceiveDir returns ~/Downloads when reachable, else the system temp dir.
func defaultReceiveDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dl := filepath.Join(home, "Downloads")
		if err := os.MkdirAll(dl, 0o755); err == nil {
			return dl
		}
	}
	return os.TempDir()
}

// saveUploadedFile streams r into dir under a sanitized, collision-free name
// without overwriting existing files.
func saveUploadedFile(dir, rawName string, r io.Reader, limit int64) (savedPath, finalName string, n int64, err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", 0, err
	}
	name := sanitizeFilename(rawName)
	tmp, err := os.CreateTemp(dir, ".rov-upload-*")
	if err != nil {
		return "", "", 0, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmpPath)
		}
	}()
	written, err := io.Copy(tmp, io.LimitReader(r, limit+1))
	if err != nil {
		tmp.Close()
		return "", "", 0, err
	}
	if written > limit {
		tmp.Close()
		return "", "", 0, errFileTooBig
	}
	if err := tmp.Close(); err != nil {
		return "", "", 0, err
	}

	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		stem, ext = name, ""
	}
	for i := 0; i < 1000; i++ {
		candidate := name
		if i > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		dest := filepath.Join(dir, candidate)
		linkErr := os.Link(tmpPath, dest)
		if linkErr == nil {
			// os.Remove(tmpPath) runs in defer; dest keeps the link.
			return dest, candidate, written, nil
		}
		if errors.Is(linkErr, os.ErrExist) {
			continue
		}
		// Fallback for filesystems without hard links (e.g. FAT/exFAT).
		if _, statErr := os.Stat(dest); statErr == nil {
			continue
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return "", "", 0, statErr
		}
		if err := os.Rename(tmpPath, dest); err != nil {
			return "", "", 0, err
		}
		cleanup = false
		return dest, candidate, written, nil
	}
	return "", "", 0, fmt.Errorf("too many files named %q in %s", name, dir)
}

// formatURIList encodes local paths as a text/uri-list body (CRLF-terminated).
func formatURIList(paths []string) []byte {
	var b strings.Builder
	for _, p := range paths {
		if p == "" {
			continue
		}
		u := url.URL{Scheme: "file", Path: filepath.ToSlash(p)}
		b.WriteString(u.String())
		b.WriteString("\r\n")
	}
	return []byte(b.String())
}

// formatGnomeCopiedFiles encodes local paths for x-special/gnome-copied-files.
func formatGnomeCopiedFiles(paths []string) []byte {
	var b strings.Builder
	b.WriteString("copy")
	for _, p := range paths {
		if p == "" {
			continue
		}
		u := url.URL{Scheme: "file", Path: filepath.ToSlash(p)}
		b.WriteByte('\n')
		b.WriteString(u.String())
	}
	return []byte(b.String())
}

// parseURIList extracts local absolute paths from text/uri-list or
// x-special/gnome-copied-files clipboard data.
func parseURIList(data []byte) []string {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	seen := map[string]struct{}{}
	var out []string
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i == 0 && (line == "copy" || line == "cut") {
			continue
		}
		u, err := url.Parse(line)
		if err != nil || u.Scheme != "file" {
			continue
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			continue
		}
		p := u.Path
		if p == "" {
			continue
		}
		p = filepath.Clean(filepath.FromSlash(p))
		if !filepath.IsAbs(p) {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out
}

// filterRegularFiles returns only existing regular files from paths.
func filterRegularFiles(paths []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, p := range paths {
		if p == "" {
			continue
		}
		clean := filepath.Clean(p)
		if _, dup := seen[clean]; dup {
			continue
		}
		info, err := os.Stat(clean)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	return out
}

// encodeDropFiles builds a Windows CF_HDROP payload (DROPFILES header +
// double-NUL-terminated UTF-16LE file list).
func encodeDropFiles(paths []string) []byte {
	var body []byte
	for _, p := range paths {
		if p == "" {
			continue
		}
		for _, u := range utf16.Encode([]rune(p)) {
			body = binary.LittleEndian.AppendUint16(body, u)
		}
		body = binary.LittleEndian.AppendUint16(body, 0)
	}
	body = binary.LittleEndian.AppendUint16(body, 0)

	// DROPFILES is 20 bytes: pFiles(4), pt.x(4), pt.y(4), fNC(4), fWide(4).
	out := make([]byte, 20+len(body))
	binary.LittleEndian.PutUint32(out[0:4], 20)
	binary.LittleEndian.PutUint32(out[16:20], 1) // fWide = TRUE
	copy(out[20:], body)
	return out
}

// decodeDropFiles parses a Windows CF_HDROP payload into file paths.
func decodeDropFiles(data []byte) []string {
	if len(data) < 20 {
		return nil
	}
	offset := int(binary.LittleEndian.Uint32(data[0:4]))
	wide := binary.LittleEndian.Uint32(data[16:20]) != 0
	if offset < 20 || offset >= len(data) {
		return nil
	}
	rest := data[offset:]
	var out []string
	if wide {
		n := len(rest) / 2
		units := make([]uint16, n)
		for i := range n {
			units[i] = binary.LittleEndian.Uint16(rest[2*i : 2*i+2])
		}
		for len(units) > 0 {
			end := 0
			for end < len(units) && units[end] != 0 {
				end++
			}
			if end == 0 {
				break
			}
			out = append(out, string(utf16.Decode(units[:end])))
			if end+1 >= len(units) {
				break
			}
			units = units[end+1:]
		}
		return out
	}
	for len(rest) > 0 {
		end := bytes.IndexByte(rest, 0)
		if end <= 0 {
			break
		}
		out = append(out, string(rest[:end]))
		if end+1 >= len(rest) {
			break
		}
		rest = rest[end+1:]
	}
	return out
}

// fileRegistry maps opaque per-session download tokens to host file paths
// that the clipboard explicitly offered. Only registered paths may be served
// by /files/download.
type fileRegistry struct {
	mu      sync.Mutex
	byID    map[string]string
	byPath  map[string]string
	order   []string
	maxSize int
}

func newFileRegistry(maxSize int) *fileRegistry {
	if maxSize <= 0 {
		maxSize = maxDownloadTokens
	}
	return &fileRegistry{
		byID:    map[string]string{},
		byPath:  map[string]string{},
		maxSize: maxSize,
	}
}

func (r *fileRegistry) Register(paths []string) []fileItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	var items []fileItem
	seen := map[string]struct{}{}
	for _, raw := range paths {
		if raw == "" {
			continue
		}
		clean := filepath.Clean(raw)
		if _, dup := seen[clean]; dup {
			continue
		}
		info, err := os.Stat(clean)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		seen[clean] = struct{}{}
		id, ok := r.byPath[clean]
		if !ok {
			var b [16]byte
			if _, err := rand.Read(b[:]); err != nil {
				continue
			}
			id = hex.EncodeToString(b[:])
			for len(r.order) >= r.maxSize {
				oldest := r.order[0]
				r.order = r.order[1:]
				if oldPath, exists := r.byID[oldest]; exists {
					delete(r.byID, oldest)
					delete(r.byPath, oldPath)
				}
			}
			r.byID[id] = clean
			r.byPath[clean] = id
			r.order = append(r.order, id)
		}
		items = append(items, fileItem{
			ID:   id,
			Name: filepath.Base(clean),
			Size: info.Size(),
		})
	}
	return items
}

func (r *fileRegistry) Lookup(id string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.byID[id]
	return p, ok
}
