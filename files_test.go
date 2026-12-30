package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func makeTestPNG(t *testing.T, w, h int, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		"report.pdf":               "report.pdf",
		"../../etc/passwd":         "passwd",
		`C:\Temp\photo.png`:        "photo.png",
		"  hello\x00world.txt.. ":  "helloworld.txt",
		"..":                       "file",
		".":                        "file",
		"":                         "file",
		"///":                      "file",
	}
	for in, want := range cases {
		if got := sanitizeFilename(in); got != want {
			t.Errorf("sanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
	longName := strings.Repeat("a", 250) + ".tar.gz"
	got := sanitizeFilename(longName)
	if len(got) > 200 || !strings.HasSuffix(got, ".gz") {
		t.Errorf("long filename not trimmed cleanly: len=%d %q", len(got), got)
	}
}

func TestSaveUploadedFileNeverOverwritesAndEnforcesLimit(t *testing.T) {
	dir := t.TempDir()
	p1, n1, sz1, err := saveUploadedFile(dir, "../notes.txt", strings.NewReader("first"), 100)
	if err != nil || n1 != "notes.txt" || sz1 != 5 {
		t.Fatalf("first save: path=%q name=%q sz=%d err=%v", p1, n1, sz1, err)
	}
	p2, n2, sz2, err := saveUploadedFile(dir, "notes.txt", strings.NewReader("second"), 100)
	if err != nil || n2 != "notes (1).txt" || sz2 != 6 {
		t.Fatalf("second save: path=%q name=%q sz=%d err=%v", p2, n2, sz2, err)
	}
	if b, _ := os.ReadFile(p1); string(b) != "first" {
		t.Fatalf("original file overwritten: %q", b)
	}
	if b, _ := os.ReadFile(p2); string(b) != "second" {
		t.Fatalf("second file content: %q", b)
	}

	if _, _, _, err := saveUploadedFile(dir, "big.bin", strings.NewReader("123456"), 5); !errors.Is(err, errFileTooBig) {
		t.Fatalf("oversized upload: got %v, want errFileTooBig", err)
	}
	// Temp files must be cleaned up after rejection.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("expected 2 files left after rejected upload, got %d", len(entries))
	}
}

func TestURIListRoundTrip(t *testing.T) {
	paths := []string{"/tmp/hello world.txt", "/tmp/a%b#c.pdf"}
	uriList := formatURIList(paths)
	if got := parseURIList(uriList); !reflect.DeepEqual(got, paths) {
		t.Fatalf("uri-list roundtrip: got %v, want %v", got, paths)
	}
	gnome := formatGnomeCopiedFiles(paths)
	if !strings.HasPrefix(string(gnome), "copy\n") {
		t.Fatalf("gnome format missing copy header: %q", gnome)
	}
	if got := parseURIList(gnome); !reflect.DeepEqual(got, paths) {
		t.Fatalf("gnome roundtrip: got %v, want %v", got, paths)
	}
	// Non-file schemes and remote hosts are ignored.
	mixed := []byte("# comment\nhttps://example.com/a\nfile://remote.host/etc/passwd\nfile://localhost/tmp/ok.txt\n")
	if got := parseURIList(mixed); !reflect.DeepEqual(got, []string{"/tmp/ok.txt"}) {
		t.Fatalf("filtered uri-list: got %v", got)
	}
}

func TestDropFilesRoundTrip(t *testing.T) {
	paths := []string{`C:\Temp\file one.txt`, `C:\Temp\café.png`}
	raw := encodeDropFiles(paths)
	if got := decodeDropFiles(raw); !reflect.DeepEqual(got, paths) {
		t.Fatalf("CF_HDROP roundtrip: got %v, want %v", got, paths)
	}
	// Malformed/truncated payloads never panic.
	for _, bad := range [][]byte{nil, {1, 2, 3}, make([]byte, 20), {0xff, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0}} {
		if got := decodeDropFiles(bad); len(got) != 0 {
			t.Errorf("bad CF_HDROP returned %v", got)
		}
	}
}

func TestFileRegistryBoundsAndFilters(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "a.txt")
	f2 := filepath.Join(dir, "b.txt")
	f3 := filepath.Join(dir, "c.txt")
	sub := filepath.Join(dir, "sub")
	os.WriteFile(f1, []byte("one"), 0o600)
	os.WriteFile(f2, []byte("two2"), 0o600)
	os.WriteFile(f3, []byte("three"), 0o600)
	os.Mkdir(sub, 0o700)

	reg := newFileRegistry(2)
	items := reg.Register([]string{f1, sub, filepath.Join(dir, "missing.txt"), f1})
	if len(items) != 1 || items[0].Name != "a.txt" || items[0].Size != 3 {
		t.Fatalf("register f1: %+v", items)
	}
	id1 := items[0].ID
	if got, ok := reg.Lookup(id1); !ok || got.path != f1 {
		t.Fatalf("lookup f1: %+v %v", got, ok)
	}
	// Registering f2 and f3 evicts f1 when maxSize=2.
	items2 := reg.Register([]string{f2, f3})
	if len(items2) != 2 {
		t.Fatalf("register f2,f3: %+v", items2)
	}
	if _, ok := reg.Lookup(id1); ok {
		t.Fatal("oldest token was not evicted")
	}
	if got, ok := reg.Lookup(items2[1].ID); !ok || got.path != f3 {
		t.Fatalf("lookup f3: %+v %v", got, ok)
	}
}

func makeIHDROnlyPNG(w, h uint32, bitDepth, colorType byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n")
	writeChunk := func(typ string, data []byte) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
		buf.Write(lenBuf[:])
		buf.WriteString(typ)
		buf.Write(data)
		crc := crc32.NewIEEE()
		crc.Write([]byte(typ))
		crc.Write(data)
		binary.BigEndian.PutUint32(lenBuf[:], crc.Sum32())
		buf.Write(lenBuf[:])
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = bitDepth
	ihdr[9] = colorType
	writeChunk("IHDR", ihdr)
	return buf.Bytes()
}

func TestSaveUploadedFileFallbackExclusive(t *testing.T) {
	dir := t.TempDir()
	noHardLink := func(string, string) error { return syscall.ENOTSUP }

	const workers = 16
	var wg sync.WaitGroup
	paths := make([]string, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			payload := strings.Repeat("x", i+1)
			p, _, _, err := saveUploadedFileWith(dir, "same.txt", strings.NewReader(payload), 1024, noHardLink)
			paths[i] = p
			errs[i] = err
		}(i)
	}
	close(start)
	wg.Wait()

	seen := map[string]bool{}
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if seen[paths[i]] {
			t.Fatalf("duplicate destination path %q", paths[i])
		}
		seen[paths[i]] = true
		b, err := os.ReadFile(paths[i])
		if err != nil {
			t.Fatalf("read %q: %v", paths[i], err)
		}
		if len(b) != i+1 {
			t.Fatalf("file %q overwritten: got len %d, want %d", paths[i], len(b), i+1)
		}
	}

	// copyExclusive must refuse to overwrite an existing file.
	src := filepath.Join(dir, "src.txt")
	dst := filepath.Join(dir, "dst.txt")
	os.WriteFile(src, []byte("new"), 0o600)
	os.WriteFile(dst, []byte("old"), 0o600)
	if err := copyExclusive(src, dst); !errors.Is(err, os.ErrExist) {
		t.Fatalf("copyExclusive overwrite: got %v, want os.ErrExist", err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "old" {
		t.Fatalf("existing file overwritten: %q", b)
	}

	// copyExclusive removes destPath when opening/copying srcPath fails.
	missingDst := filepath.Join(dir, "should-not-exist.txt")
	if err := copyExclusive(filepath.Join(dir, "missing-src.txt"), missingDst); err == nil {
		t.Fatal("copyExclusive with missing src unexpectedly succeeded")
	}
	if _, err := os.Stat(missingDst); !os.IsNotExist(err) {
		t.Fatalf("copyExclusive left destination behind after error: %v", err)
	}
}

func TestValidatePNGEnforcesPixelAndByteBudget(t *testing.T) {
	// 10000x10000 8-bit RGBA: 100M px > maxDIBPixels (64M).
	tooManyPixels := makeIHDROnlyPNG(10000, 10000, 8, 6)
	if err := validatePNG(tooManyPixels); !errors.Is(err, errImageInvalid) {
		t.Fatalf("validatePNG oversized pixel count: got %v, want errImageInvalid", err)
	}
	if _, err := pngToDIB(tooManyPixels); !errors.Is(err, errImageInvalid) {
		t.Fatalf("pngToDIB oversized pixel count: got %v, want errImageInvalid", err)
	}

	// 6000x6000 16-bit RGBA: 36M px * 8 bytes = 288 MB > 256 MB cap.
	tooManyBytes := makeIHDROnlyPNG(6000, 6000, 16, 6)
	if err := validatePNG(tooManyBytes); !errors.Is(err, errImageInvalid) {
		t.Fatalf("validatePNG 16-bit byte budget: got %v, want errImageInvalid", err)
	}
	if _, err := pngToDIB(tooManyBytes); !errors.Is(err, errImageInvalid) {
		t.Fatalf("pngToDIB 16-bit byte budget: got %v, want errImageInvalid", err)
	}

	// 6000x6000 16-bit grayscale (colorType 0): tRNS promotes to NRGBA64 (8 B/px -> 288 MB > 256 MB cap).
	gray16Budget := makeIHDROnlyPNG(6000, 6000, 16, 0)
	if err := validatePNG(gray16Budget); !errors.Is(err, errImageInvalid) {
		t.Fatalf("validatePNG 16-bit gray byte budget: got %v, want errImageInvalid", err)
	}
	if _, err := pngToDIB(gray16Budget); !errors.Is(err, errImageInvalid) {
		t.Fatalf("pngToDIB 16-bit gray byte budget: got %v, want errImageInvalid", err)
	}
}

func TestDownloadTokenRejectsReplacementAndEnforcesSizeLimit(t *testing.T) {
	dir := t.TempDir()
	orig := filepath.Join(dir, "doc.txt")
	if err := os.WriteFile(orig, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}

	big := filepath.Join(dir, "huge.bin")
	bf, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := bf.Truncate(maxUploadFile + 1); err != nil {
		bf.Close()
		t.Fatal(err)
	}
	bf.Close()

	clip := &richFakeClipboard{}
	clip.SetFiles([]string{orig, big})
	s := NewServer("secret", &fakeScreen{}, clip)

	// Registration skips the oversized file and issues a token only for orig.
	w := httptest.NewRecorder()
	s.ServeHTTP(w, request("POST", "/clipboard/get", "127.0.0.1:9", map[string]string{
		"Cookie":       cookieName + "=secret",
		"Content-Type": "application/json",
	}, `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("/clipboard/get: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Files []fileItem `json:"files"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Files) != 1 || resp.Files[0].Name != "doc.txt" {
		t.Fatalf("expected only doc.txt registered, got %+v", resp.Files)
	}
	token1 := resp.Files[0].ID

	// Atomically replace orig with a different file (new inode).
	repl := filepath.Join(dir, "doc.txt.new")
	if err := os.WriteFile(repl, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(repl, orig); err != nil {
		t.Fatal(err)
	}

	// Old token must be rejected with 404.
	w = httptest.NewRecorder()
	s.ServeHTTP(w, request("GET", "/files/download?id="+token1, "127.0.0.1:9", map[string]string{
		"Cookie": cookieName + "=secret",
	}, ""))
	if w.Code != http.StatusNotFound {
		t.Fatalf("replaced file download: got %d (%q), want 404", w.Code, w.Body.String())
	}

	// Re-registering the replaced path issues a new token pointing to the replacement.
	reReg := s.downloads.Register([]string{orig})
	if len(reReg) != 1 || reReg[0].ID == token1 {
		t.Fatalf("expected new token for replaced file, old=%q got=%+v", token1, reReg)
	}
	token2 := reReg[0].ID

	// If the registered file grows past maxUploadFile before download, reject with 413.
	if err := os.Truncate(orig, maxUploadFile+1); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	s.ServeHTTP(w, request("GET", "/files/download?id="+token2, "127.0.0.1:9", map[string]string{
		"Cookie": cookieName + "=secret",
	}, ""))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("grown file download: got %d, want 413", w.Code)
	}
}

func TestExactMediaTypeMatching(t *testing.T) {
	clip := &richFakeClipboard{}
	s := NewServer("secret", &fakeScreen{}, clip)
	pngBytes := makeTestPNG(t, 2, 2, color.NRGBA{R: 1, G: 2, B: 3, A: 255})

	// JSON endpoints reject subtype prefixes and accept normalized mixed case + params.
	for ct, want := range map[string]int{
		"application/json-extra":            http.StatusUnsupportedMediaType,
		"APPLICATION/JSON; charset=UTF-8":   http.StatusNoContent,
		"  application/json ; charset=utf8": http.StatusNoContent,
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, request("POST", "/input", "127.0.0.1:9", map[string]string{
			"Cookie":       cookieName + "=secret",
			"Content-Type": ct,
		}, `[]`))
		if w.Code != want {
			t.Errorf("/input Content-Type %q: got %d, want %d", ct, w.Code, want)
		}
	}

	// PNG endpoint rejects subtype prefixes and accepts normalized mixed case + params.
	for ct, want := range map[string]int{
		"image/png-extra":      http.StatusUnsupportedMediaType,
		"IMAGE/PNG; charset=x": http.StatusNoContent,
	} {
		r := httptest.NewRequest("POST", "/clipboard/image", bytes.NewReader(pngBytes))
		r.Host = "127.0.0.1:9"
		r.Header.Set("Cookie", cookieName+"=secret")
		r.Header.Set("Content-Type", ct)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("/clipboard/image Content-Type %q: got %d, want %d", ct, w.Code, want)
		}
	}
}

func TestPNGAndDIBRoundTrip(t *testing.T) {
	want := color.NRGBA{R: 0x12, G: 0x34, B: 0x56, A: 0xff}
	pngBytes := makeTestPNG(t, 3, 2, want)
	if err := validatePNG(pngBytes); err != nil {
		t.Fatal(err)
	}
	if err := validatePNG([]byte("not a png")); !errors.Is(err, errImageInvalid) {
		t.Fatalf("invalid png error: %v", err)
	}

	dib, err := pngToDIB(pngBytes)
	if err != nil {
		t.Fatal(err)
	}
	outPNG, err := dibToPNG(dib)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(outPNG))
	if err != nil {
		t.Fatal(err)
	}
	if got := color.NRGBAModel.Convert(img.At(1, 1)).(color.NRGBA); got != want {
		t.Fatalf("pixel roundtrip: got %+v, want %+v", got, want)
	}

	// Zero-alpha 32-bit BI_RGB DIBs (common from Windows GDI) must decode opaque.
	for i := dibHeaderSize + 3; i < len(dib); i += 4 {
		dib[i] = 0
	}
	opaquePNG, err := dibToPNG(dib)
	if err != nil {
		t.Fatal(err)
	}
	img2, err := png.Decode(bytes.NewReader(opaquePNG))
	if err != nil {
		t.Fatal(err)
	}
	if got := color.NRGBAModel.Convert(img2.At(0, 0)).(color.NRGBA); got.A != 0xff || got.R != want.R {
		t.Fatalf("zero-alpha DIB did not restore opacity: %+v", got)
	}
}

type richFakeClipboard struct {
	mu    sync.Mutex
	text  string
	image []byte
	files []string
}

func (c *richFakeClipboard) SetText(text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.text, c.image, c.files = text, nil, nil
	return nil
}
func (c *richFakeClipboard) Text() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.text, nil
}
func (c *richFakeClipboard) SetImage(pngData []byte) error {
	if err := validatePNG(pngData); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.text, c.image, c.files = "", bytes.Clone(pngData), nil
	return nil
}
func (c *richFakeClipboard) Image() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.image), nil
}
func (c *richFakeClipboard) SetFiles(paths []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.text, c.image, c.files = "", nil, append([]string(nil), paths...)
	return nil
}
func (c *richFakeClipboard) Files() ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return filterRegularFiles(c.files), nil
}

func TestServerFilesUploadAndDownload(t *testing.T) {
	clip := &richFakeClipboard{}
	s := NewServer("secret", &fakeScreen{}, clip)
	s.receiveDir = t.TempDir()

	// /info advertises image + file capabilities.
	w := httptest.NewRecorder()
	s.ServeHTTP(w, request("GET", "/info", "127.0.0.1:9", map[string]string{"Cookie": cookieName + "=secret"}, ""))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"clipboardImage":true`) || !strings.Contains(w.Body.String(), `"clipboardFiles":true`) {
		t.Fatalf("/info capabilities: %d %s", w.Code, w.Body.String())
	}

	makeUpload := func(filename, content string, headers map[string]string, target string) *http.Request {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		pw, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		pw.Write([]byte(content))
		mw.Close()
		r := httptest.NewRequest("POST", target, &body)
		r.Host = "127.0.0.1:9"
		r.Header.Set("Content-Type", mw.FormDataContentType())
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}

	// Missing X-ROV-Upload header is refused.
	w = httptest.NewRecorder()
	s.ServeHTTP(w, makeUpload("a.txt", "hi", map[string]string{"Cookie": cookieName + "=secret"}, "/files/upload"))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing upload header: got %d, want 400", w.Code)
	}

	// Cross-site Origin is refused.
	w = httptest.NewRecorder()
	s.ServeHTTP(w, makeUpload("a.txt", "hi", map[string]string{
		"Cookie":       cookieName + "=secret",
		"X-ROV-Upload": "1",
		"Origin":       "https://evil.example",
	}, "/files/upload"))
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-site upload: got %d, want 403", w.Code)
	}

	// Valid upload saves sanitized file and places it on the host clipboard.
	w = httptest.NewRecorder()
	s.ServeHTTP(w, makeUpload("../../report.txt", "hello world", map[string]string{
		"Cookie":       cookieName + "=secret",
		"X-ROV-Upload": "1",
	}, "/files/upload"))
	if w.Code != http.StatusOK {
		t.Fatalf("valid upload: %d %s", w.Code, w.Body.String())
	}
	var upResp struct {
		Dir       string `json:"dir"`
		Clipboard bool   `json:"clipboard"`
		Files     []struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		} `json:"files"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &upResp); err != nil {
		t.Fatal(err)
	}
	if !upResp.Clipboard || len(upResp.Files) != 1 || upResp.Files[0].Name != "report.txt" || upResp.Files[0].Size != 11 {
		t.Fatalf("unexpected upload response: %+v", upResp)
	}
	savedPath := filepath.Join(s.receiveDir, "report.txt")
	if b, err := os.ReadFile(savedPath); err != nil || string(b) != "hello world" {
		t.Fatalf("saved file mismatch: %q %v", b, err)
	}

	// /clipboard/get returns the copied file token; /files/download serves it.
	w = httptest.NewRecorder()
	s.ServeHTTP(w, request("POST", "/clipboard/get", "127.0.0.1:9", map[string]string{
		"Cookie":       cookieName + "=secret",
		"Content-Type": "application/json",
	}, `{}`))
	if w.Code != http.StatusOK {
		t.Fatalf("/clipboard/get: %d %s", w.Code, w.Body.String())
	}
	var getResp struct {
		Text  string     `json:"text"`
		Files []fileItem `json:"files"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &getResp); err != nil {
		t.Fatal(err)
	}
	if len(getResp.Files) != 1 || getResp.Files[0].Name != "report.txt" {
		t.Fatalf("expected file item from /clipboard/get: %+v", getResp)
	}

	w = httptest.NewRecorder()
	s.ServeHTTP(w, request("GET", "/files/download?id="+getResp.Files[0].ID, "127.0.0.1:9", map[string]string{
		"Cookie": cookieName + "=secret",
	}, ""))
	if w.Code != http.StatusOK || w.Body.String() != "hello world" {
		t.Fatalf("download failed: %d %q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Header().Get("Content-Disposition"), "attachment") || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing download safety headers: %v", w.Header())
	}

	// Unknown or arbitrary path token is refused with 404.
	for _, badID := range []string{"", "doesnotexist", "/etc/passwd"} {
		w = httptest.NewRecorder()
		s.ServeHTTP(w, request("GET", "/files/download?id="+badID, "127.0.0.1:9", map[string]string{
			"Cookie": cookieName + "=secret",
		}, ""))
		if w.Code != http.StatusNotFound {
			t.Fatalf("bad download id %q: got %d, want 404", badID, w.Code)
		}
	}
}

func TestServerClipboardImageRoundTrip(t *testing.T) {
	clip := &richFakeClipboard{}
	s := NewServer("secret", &fakeScreen{}, clip)
	pngBytes := makeTestPNG(t, 4, 4, color.NRGBA{R: 0xaa, G: 0xbb, B: 0xcc, A: 0xff})

	// Non-PNG content type is rejected.
	r := httptest.NewRequest("POST", "/clipboard/image", bytes.NewReader(pngBytes))
	r.Host = "127.0.0.1:9"
	r.Header.Set("Cookie", cookieName+"=secret")
	r.Header.Set("Content-Type", "image/jpeg")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-PNG content type: got %d, want 415", w.Code)
	}

	// Invalid PNG bytes are rejected with 400.
	r = httptest.NewRequest("POST", "/clipboard/image", strings.NewReader("not-png"))
	r.Host = "127.0.0.1:9"
	r.Header.Set("Cookie", cookieName+"=secret")
	r.Header.Set("Content-Type", "image/png")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid PNG bytes: got %d, want 400", w.Code)
	}

	// Valid PNG succeeds, /clipboard/get flags hasImage, and /clipboard/image/get returns exact bytes.
	r = httptest.NewRequest("POST", "/clipboard/image", bytes.NewReader(pngBytes))
	r.Host = "127.0.0.1:9"
	r.Header.Set("Cookie", cookieName+"=secret")
	r.Header.Set("Content-Type", "image/png")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("valid PNG set: got %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	s.ServeHTTP(w, request("POST", "/clipboard/get", "127.0.0.1:9", map[string]string{
		"Cookie":       cookieName + "=secret",
		"Content-Type": "application/json",
	}, `{}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"hasImage":true`) {
		t.Fatalf("/clipboard/get did not signal hasImage: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	s.ServeHTTP(w, request("POST", "/clipboard/image/get", "127.0.0.1:9", map[string]string{
		"Cookie":       cookieName + "=secret",
		"Content-Type": "application/json",
	}, `{}`))
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "image/png" || !bytes.Equal(w.Body.Bytes(), pngBytes) {
		t.Fatalf("/clipboard/image/get mismatch: %d ct=%q len=%d", w.Code, w.Header().Get("Content-Type"), w.Body.Len())
	}
}

func TestX11ClipboardImageAndFiles(t *testing.T) {
	c, x := newFakeClipboard(t)
	pngBytes := makeTestPNG(t, 2, 2, color.NRGBA{R: 10, G: 20, B: 30, A: 255})

	if err := c.SetImage(pngBytes); err != nil {
		t.Fatal(err)
	}
	if text, err := c.Text(); err != nil || text != "" {
		t.Fatalf("image clipboard leaked as text: %q %v", text, err)
	}
	if got, err := c.Image(); err != nil || !bytes.Equal(got, pngBytes) {
		t.Fatalf("own image readback failed: len=%d err=%v", len(got), err)
	}
	if typ, data := x.otherPastes("image/png"); typ != "image/png" || !bytes.Equal(data, pngBytes) {
		t.Fatalf("other program image paste: typ=%q len=%d", typ, len(data))
	}

	// Another X11 app copies an image.
	x.otherCopies(pngBytes, "image/png", 0)
	if got, err := c.Image(); err != nil || !bytes.Equal(got, pngBytes) {
		t.Fatalf("read image from other X11 owner: len=%d err=%v", len(got), err)
	}

	// SetFiles offers text/uri-list and x-special/gnome-copied-files.
	dir := t.TempDir()
	f := filepath.Join(dir, "sample file.txt")
	os.WriteFile(f, []byte("ok"), 0o600)
	if err := c.SetFiles([]string{f}); err != nil {
		t.Fatal(err)
	}
	if typ, data := x.otherPastes("text/uri-list"); typ != "text/uri-list" || !reflect.DeepEqual(parseURIList(data), []string{f}) {
		t.Fatalf("other program uri-list paste: typ=%q data=%q", typ, data)
	}
	if typ, data := x.otherPastes("x-special/gnome-copied-files"); typ != "x-special/gnome-copied-files" || !strings.HasPrefix(string(data), "copy\n") {
		t.Fatalf("other program gnome-copied-files paste: typ=%q data=%q", typ, data)
	}

	// Another X11 app copies a file URI list.
	x.otherCopies(formatURIList([]string{f}), "text/uri-list", 0)
	if got, err := c.Files(); err != nil || !reflect.DeepEqual(got, []string{f}) {
		t.Fatalf("read files from other X11 owner: got %v err=%v", got, err)
	}
}
