package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type dynamicScreen struct {
	mu       sync.Mutex
	monitors []Monitor
	active   int
	pixels   []byte
}

func newDynamicScreen() *dynamicScreen {
	s := &dynamicScreen{
		monitors: []Monitor{
			{Name: "DP-1", X: 0, Y: 0, Width: 128, Height: 64, Primary: true, Active: true},
			{Name: "HDMI-1", X: 128, Y: 0, Width: 192, Height: 128, Primary: false, Active: false},
		},
	}
	s.pixels = make([]byte, 128*64*4)
	return s
}

func (d *dynamicScreen) Size() (int, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	m := d.monitors[d.active]
	return m.Width, m.Height
}

func (d *dynamicScreen) Capture() ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]byte, len(d.pixels))
	copy(out, d.pixels)
	return out, nil
}

func (d *dynamicScreen) paintPixel(x, y int, r, g, b byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	m := d.monitors[d.active]
	off := (y*m.Width + x) * 4
	d.pixels[off], d.pixels[off+1], d.pixels[off+2], d.pixels[off+3] = b, g, r, 0xff
}

func (d *dynamicScreen) Move(x, y int) error              { return nil }
func (d *dynamicScreen) Button(b int, down bool) error    { return nil }
func (d *dynamicScreen) Key(sym uint32, down, s bool) error { return nil }

func (d *dynamicScreen) Monitors() []Monitor {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]Monitor, len(d.monitors))
	copy(out, d.monitors)
	return out
}

func (d *dynamicScreen) SelectMonitor(name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	idx, err := findMonitor(d.monitors, name)
	if err != nil {
		return err
	}
	d.monitors[d.active].Active = false
	d.active = idx
	d.monitors[d.active].Active = true
	m := d.monitors[d.active]
	d.pixels = make([]byte, m.Width*m.Height*4)
	return nil
}

func readDeltaFrame(t *testing.T, r io.Reader) (w, h int, flags byte, tiles []DecodedTile) {
	t.Helper()
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatalf("read delta frame length: %v", err)
	}
	n := binary.BigEndian.Uint32(hdr[:])
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		t.Fatalf("read delta frame payload: %v", err)
	}
	w, h, flags, tiles, err := DecodeTileFrame(payload)
	if err != nil {
		t.Fatalf("DecodeTileFrame: %v", err)
	}
	return w, h, flags, tiles
}

func TestServerDeltaStreamMonitorAndQuality(t *testing.T) {
	scr := newDynamicScreen()
	s := NewServer("secret", scr, nil)
	ts := httptest.NewServer(s)
	defer ts.Close()

	// Check /monitors and /quality refusal.
	req, _ := http.NewRequest("GET", ts.URL+"/monitors", nil)
	req.Header.Set("Cookie", cookieName+"=secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var mResp struct {
		Monitors []Monitor `json:"monitors"`
	}
	json.NewDecoder(resp.Body).Decode(&mResp)
	resp.Body.Close()
	if len(mResp.Monitors) != 2 || mResp.Monitors[0].Name != "DP-1" || !mResp.Monitors[0].Active {
		t.Fatalf("unexpected /monitors: %+v", mResp.Monitors)
	}

	// Open /delta stream and verify initial keyframe -> single-tile delta -> monitor switch keyframe.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dreq, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/delta", nil)
	dreq.Header.Set("Cookie", cookieName+"=secret")
	dresp, err := http.DefaultClient.Do(dreq)
	if err != nil {
		t.Fatal(err)
	}
	defer dresp.Body.Close()
	if dresp.StatusCode != http.StatusOK {
		t.Fatalf("/delta status: %d", dresp.StatusCode)
	}

	// 1. First frame must be a full 128x64 keyframe (2 tiles).
	w, h, flags, tiles := readDeltaFrame(t, dresp.Body)
	if w != 128 || h != 64 || flags&tileFlagKeyframe == 0 || len(tiles) != 2 {
		t.Fatalf("first delta frame: %dx%d flags=%x tiles=%d", w, h, flags, len(tiles))
	}

	// 2. Touch one pixel in the left tile -> next frame must be a 1-tile delta (non-keyframe).
	scr.paintPixel(5, 5, 250, 10, 10)
	w, h, flags, tiles = readDeltaFrame(t, dresp.Body)
	if w != 128 || h != 64 || flags&tileFlagKeyframe != 0 || len(tiles) != 1 || tiles[0].X != 0 {
		t.Fatalf("second delta frame: %dx%d flags=%x tiles=%+v", w, h, flags, tiles)
	}

	// 3. Switch quality to crisp -> forces a keyframe.
	qreq, _ := http.NewRequest("POST", ts.URL+"/quality", strings.NewReader(`{"quality":"crisp"}`))
	qreq.Header.Set("Cookie", cookieName+"=secret")
	qreq.Header.Set("Content-Type", "application/json")
	qresp, err := http.DefaultClient.Do(qreq)
	if err != nil || qresp.StatusCode != http.StatusNoContent {
		t.Fatalf("/quality crisp: %v status=%v", err, qresp)
	}
	qresp.Body.Close()

	w, h, flags, tiles = readDeltaFrame(t, dresp.Body)
	if flags&tileFlagKeyframe == 0 || len(tiles) != 2 {
		t.Fatalf("quality change did not emit keyframe: flags=%x tiles=%d", flags, len(tiles))
	}

	// Invalid quality rejected with 400.
	badQ, _ := http.NewRequest("POST", ts.URL+"/quality", strings.NewReader(`{"quality":"ultra"}`))
	badQ.Header.Set("Cookie", cookieName+"=secret")
	badQ.Header.Set("Content-Type", "application/json")
	badQResp, _ := http.DefaultClient.Do(badQ)
	badQResp.Body.Close()
	if badQResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid quality: got %d, want 400", badQResp.StatusCode)
	}

	// 4. Switch monitor to HDMI-1 (192x128) -> forces a 192x128 keyframe (3x2 = 6 tiles).
	swReq, _ := http.NewRequest("POST", ts.URL+"/monitor", strings.NewReader(`{"name":"HDMI-1"}`))
	swReq.Header.Set("Cookie", cookieName+"=secret")
	swReq.Header.Set("Content-Type", "application/json")
	swResp, err := http.DefaultClient.Do(swReq)
	if err != nil || swResp.StatusCode != http.StatusOK {
		t.Fatalf("/monitor switch: %v status=%v", err, swResp)
	}
	swResp.Body.Close()

	w, h, flags, tiles = readDeltaFrame(t, dresp.Body)
	if w != 192 || h != 128 || flags&tileFlagKeyframe == 0 || len(tiles) != 6 {
		t.Fatalf("monitor switch frame: %dx%d flags=%x tiles=%d", w, h, flags, len(tiles))
	}

	// Unknown monitor rejected with 400.
	badM, _ := http.NewRequest("POST", ts.URL+"/monitor", strings.NewReader(`{"name":"NOPE"}`))
	badM.Header.Set("Cookie", cookieName+"=secret")
	badM.Header.Set("Content-Type", "application/json")
	badMResp, _ := http.DefaultClient.Do(badM)
	badMResp.Body.Close()
	if badMResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown monitor: got %d, want 400", badMResp.StatusCode)
	}
}

func readFirstMJPEGFrame(t *testing.T, r io.Reader) (int, int) {
	t.Helper()
	br := bufio.NewReader(r)
	// Skip multipart headers up to blank line.
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read MJPEG header: %v", err)
		}
		if line == "\r\n" || line == "\n" {
			break
		}
	}
	// Read JPEG bytes through EOI (0xFF 0xD9) so a single frame works on a static screen.
	var data []byte
	var prev byte
	for {
		b, err := br.ReadByte()
		if err != nil {
			t.Fatalf("read MJPEG frame: %v", err)
		}
		data = append(data, b)
		if prev == 0xff && b == 0xd9 {
			break
		}
		prev = b
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode MJPEG config: %v", err)
	}
	return cfg.Width, cfg.Height
}

func TestMJPEGReconnectDoesNotServeStaleMonitor(t *testing.T) {
	scr := newDynamicScreen()
	s := NewServer("secret", scr, nil)
	ts := httptest.NewServer(s)
	defer ts.Close()

	// 1. Connect MJPEG viewer on DP-1 (128x64) so s.frame caches DP-1, then disconnect.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 3*time.Second)
	req1, _ := http.NewRequestWithContext(ctx1, "GET", ts.URL+"/stream", nil)
	req1.Header.Set("Cookie", cookieName+"=secret")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	w1, h1 := readFirstMJPEGFrame(t, resp1.Body)
	resp1.Body.Close()
	cancel1()
	if w1 != 128 || h1 != 64 {
		t.Fatalf("first MJPEG frame: %dx%d, want 128x64", w1, h1)
	}

	// 2. Connect a delta viewer and switch to HDMI-1 (192x128) while no MJPEG viewer is connected.
	ctxD, cancelD := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelD()
	dreq, _ := http.NewRequestWithContext(ctxD, "GET", ts.URL+"/delta", nil)
	dreq.Header.Set("Cookie", cookieName+"=secret")
	dresp, err := http.DefaultClient.Do(dreq)
	if err != nil {
		t.Fatal(err)
	}
	defer dresp.Body.Close()
	readDeltaFrame(t, dresp.Body)

	swReq, _ := http.NewRequest("POST", ts.URL+"/monitor", strings.NewReader(`{"name":"HDMI-1"}`))
	swReq.Header.Set("Cookie", cookieName+"=secret")
	swReq.Header.Set("Content-Type", "application/json")
	swResp, err := http.DefaultClient.Do(swReq)
	if err != nil || swResp.StatusCode != http.StatusOK {
		t.Fatalf("/monitor switch: %v status=%v", err, swResp)
	}
	swResp.Body.Close()
	readDeltaFrame(t, dresp.Body)

	// 3. Reconnect MJPEG viewer: first frame MUST be HDMI-1 (192x128), never stale DP-1 (128x64).
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	req2, _ := http.NewRequestWithContext(ctx2, "GET", ts.URL+"/stream", nil)
	req2.Header.Set("Cookie", cookieName+"=secret")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	w2, h2 := readFirstMJPEGFrame(t, resp2.Body)
	if w2 != 192 || h2 != 128 {
		t.Fatalf("reconnected MJPEG got stale monitor %dx%d, want 192x128", w2, h2)
	}
}

func TestStreamCancellationExitsCleanly(t *testing.T) {
	scr := newDynamicScreen()
	s := NewServer("secret", scr, nil)

	for _, path := range []string{"/delta", "/stream"} {
		for i := 0; i < 20; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			r := httptest.NewRequest("GET", path, nil).WithContext(ctx)
			r.Host = "127.0.0.1:9"
			r.Header.Set("Cookie", cookieName+"=secret")
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				s.ServeHTTP(w, r)
				close(done)
			}()
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatalf("%s iteration %d hung after cancellation", path, i)
			}
		}
	}
	s.mu.Lock()
	viewers, mjpeg, delta := s.viewers, s.mjpegViewers, s.deltaViewers
	s.mu.Unlock()
	if viewers != 0 || mjpeg != 0 || delta != 0 {
		t.Fatalf("leaked viewer counts: viewers=%d mjpeg=%d delta=%d", viewers, mjpeg, delta)
	}
}

type flakyCaptureScreen struct {
	*dynamicScreen
	mu    sync.Mutex
	fails int
	calls int
}

func (f *flakyCaptureScreen) Capture() ([]byte, error) {
	f.mu.Lock()
	f.calls++
	if f.fails > 0 {
		f.fails--
		f.mu.Unlock()
		return nil, errors.New("transient capture failure")
	}
	f.mu.Unlock()
	return f.dynamicScreen.Capture()
}

func TestMJPEGReconnectRetriesKeyframeAfterCaptureError(t *testing.T) {
	scr := &flakyCaptureScreen{dynamicScreen: newDynamicScreen()}
	s := NewServer("secret", scr, nil)
	ts := httptest.NewServer(s)
	defer ts.Close()

	// 1. Prime cached frame on the unchanged screen.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 3*time.Second)
	req1, _ := http.NewRequestWithContext(ctx1, "GET", ts.URL+"/stream", nil)
	req1.Header.Set("Cookie", cookieName+"=secret")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	w1, h1 := readFirstMJPEGFrame(t, resp1.Body)
	resp1.Body.Close()
	cancel1()
	if w1 != 128 || h1 != 64 {
		t.Fatalf("first MJPEG frame: %dx%d, want 128x64", w1, h1)
	}
	// Wait until captureLoop sees zero viewers so the reconnect triggers a fresh capture.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		v := s.viewers
		s.mu.Unlock()
		if v == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 2. Make the first capture after reconnect fail; the screen never changes.
	scr.mu.Lock()
	scr.fails = 1
	scr.mu.Unlock()

	ctx2, cancel2 := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel2()
	req2, _ := http.NewRequestWithContext(ctx2, "GET", ts.URL+"/stream", nil)
	req2.Header.Set("Cookie", cookieName+"=secret")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()

	w2, h2 := readFirstMJPEGFrame(t, resp2.Body)
	if w2 != 128 || h2 != 64 {
		t.Fatalf("reconnected MJPEG frame after transient error: %dx%d, want 128x64", w2, h2)
	}
	scr.mu.Lock()
	left := scr.fails
	scr.mu.Unlock()
	if left != 0 {
		t.Fatalf("expected transient capture error to be exercised, fails left=%d", left)
	}
}
