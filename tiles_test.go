package main

import (
	"bytes"
	"encoding/binary"
	"image/jpeg"
	"testing"
)

func makeBGRX(w, h int, r, g, b byte) []byte {
	buf := make([]byte, w*h*4)
	for i := 0; i < len(buf); i += 4 {
		buf[i] = b
		buf[i+1] = g
		buf[i+2] = r
		buf[i+3] = 0xff
	}
	return buf
}

func fillBGRXRect(buf []byte, w, x0, y0, rw, rh int, r, g, b byte) {
	stride := w * 4
	for y := y0; y < y0+rh; y++ {
		for x := x0; x < x0+rw; x++ {
			off := y*stride + x*4
			buf[off] = b
			buf[off+1] = g
			buf[off+2] = r
			buf[off+3] = 0xff
		}
	}
}

func absDiff(a, b int) int {
	if a < b {
		return b - a
	}
	return a - b
}

func TestTileQualityHelpers(t *testing.T) {
	cases := []struct {
		in   string
		want int
		ok   bool
	}{
		{"fast", qualityFast, true},
		{"  FAST ", qualityFast, true},
		{"balanced", qualityBalanced, true},
		{"Balanced", qualityBalanced, true},
		{"crisp", qualityCrisp, true},
		{" CRISP\t", qualityCrisp, true},
		{"ultra", 0, false},
		{"", 0, false},
	}
	for _, tc := range cases {
		got, ok := parseQuality(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseQuality(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	if got := qualityName(qualityFast); got != "fast" {
		t.Errorf("qualityName(%d) = %q, want fast", qualityFast, got)
	}
	if got := qualityName(qualityBalanced); got != "balanced" {
		t.Errorf("qualityName(%d) = %q, want balanced", qualityBalanced, got)
	}
	if got := qualityName(qualityCrisp); got != "crisp" {
		t.Errorf("qualityName(%d) = %q, want crisp", qualityCrisp, got)
	}
	if got := qualityName(0); got != "balanced" {
		t.Errorf("qualityName(0) = %q, want balanced", got)
	}

	enc := NewTileEncoder(-5)
	if enc.Quality() != qualityBalanced {
		t.Errorf("NewTileEncoder(-5).Quality() = %d, want %d", enc.Quality(), qualityBalanced)
	}
	enc = NewTileEncoder(999)
	if enc.Quality() != qualityBalanced {
		t.Errorf("NewTileEncoder(999).Quality() = %d, want %d", enc.Quality(), qualityBalanced)
	}
}

func TestTileKeyframeEdgeTilesAndColors(t *testing.T) {
	const w, h = 130, 70
	bgrx := makeBGRX(w, h, 20, 40, 200)
	// Paint distinct colors into each of the 3x2 tiles.
	wantRGB := [6][3]byte{
		{220, 30, 30},  // (0,0) 64x64
		{30, 200, 30},  // (64,0) 64x64
		{30, 40, 220},  // (128,0) 2x64
		{230, 210, 20}, // (0,64) 64x6
		{210, 30, 210}, // (64,64) 64x6
		{20, 210, 220}, // (128,64) 2x6
	}
	rects := [6][4]int{
		{0, 0, 64, 64},
		{64, 0, 64, 64},
		{128, 0, 2, 64},
		{0, 64, 64, 6},
		{64, 64, 64, 6},
		{128, 64, 2, 6},
	}
	for i, r := range rects {
		fillBGRXRect(bgrx, w, r[0], r[1], r[2], r[3], wantRGB[i][0], wantRGB[i][1], wantRGB[i][2])
	}

	enc := NewTileEncoder(qualityCrisp)
	frame, dirty, total, err := enc.Encode(bgrx, w, h)
	if err != nil {
		t.Fatalf("Encode keyframe failed: %v", err)
	}
	if dirty != 6 || total != 6 {
		t.Fatalf("got dirty=%d total=%d, want 6/6", dirty, total)
	}

	dw, dh, flags, tiles, err := DecodeTileFrame(frame)
	if err != nil {
		t.Fatalf("DecodeTileFrame failed: %v", err)
	}
	if dw != w || dh != h {
		t.Fatalf("decoded size %dx%d, want %dx%d", dw, dh, w, h)
	}
	if flags != tileFlagKeyframe {
		t.Fatalf("flags = %#x, want %#x", flags, tileFlagKeyframe)
	}
	if len(tiles) != 6 {
		t.Fatalf("len(tiles) = %d, want 6", len(tiles))
	}

	for i, tile := range tiles {
		want := rects[i]
		if tile.X != want[0] || tile.Y != want[1] || tile.W != want[2] || tile.H != want[3] {
			t.Errorf("tile[%d] rect = (%d,%d,%d,%d), want (%d,%d,%d,%d)",
				i, tile.X, tile.Y, tile.W, tile.H, want[0], want[1], want[2], want[3])
		}
		img, err := jpeg.Decode(bytes.NewReader(tile.JPEG))
		if err != nil {
			t.Fatalf("tile[%d] jpeg.Decode failed: %v", i, err)
		}
		b := img.Bounds()
		if b.Dx() != want[2] || b.Dy() != want[3] {
			t.Errorf("tile[%d] decoded dims = %dx%d, want %dx%d", i, b.Dx(), b.Dy(), want[2], want[3])
		}
		r16, g16, b16, _ := img.At(b.Min.X, b.Min.Y).RGBA()
		gr, gg, gb := int(r16>>8), int(g16>>8), int(b16>>8)
		wr, wg, wb := int(wantRGB[i][0]), int(wantRGB[i][1]), int(wantRGB[i][2])
		if absDiff(gr, wr) > 12 || absDiff(gg, wg) > 12 || absDiff(gb, wb) > 12 {
			t.Errorf("tile[%d] color = (%d,%d,%d), want ~(%d,%d,%d)", i, gr, gg, gb, wr, wg, wb)
		}
	}
}

func TestTileUnchangedAndSinglePatchDelta(t *testing.T) {
	const w, h = 320, 240
	bgrx := makeBGRX(w, h, 30, 50, 80)
	// Add mild pattern so keyframe JPEG is realistic.
	for y := 0; y < h; y += 16 {
		fillBGRXRect(bgrx, w, 0, y, w, 4, byte(y), 120, 200)
	}

	enc := NewTileEncoder(qualityBalanced)
	keyFrame, dirty, total, err := enc.Encode(bgrx, w, h)
	if err != nil {
		t.Fatalf("keyframe Encode failed: %v", err)
	}
	const wantTotal = 5 * 4
	if dirty != wantTotal || total != wantTotal {
		t.Fatalf("keyframe got dirty=%d total=%d, want %d/%d", dirty, total, wantTotal, wantTotal)
	}

	// Hold a copy to verify later Encode calls do not overwrite it.
	keyCopy := append([]byte(nil), keyFrame...)

	// Identical second frame produces nil, 0, total, nil.
	same, dirty, total, err := enc.Encode(bgrx, w, h)
	if err != nil {
		t.Fatalf("unchanged Encode failed: %v", err)
	}
	if same != nil || dirty != 0 || total != wantTotal {
		t.Fatalf("unchanged got (len=%d, dirty=%d, total=%d), want (nil, 0, %d)", len(same), dirty, total, wantTotal)
	}

	// Edit a 10x10 patch cleanly inside tile (1, 1) -> pixel (70, 70).
	fillBGRXRect(bgrx, w, 70, 70, 10, 10, 240, 20, 10)
	delta, dirty, total, err := enc.Encode(bgrx, w, h)
	if err != nil {
		t.Fatalf("delta Encode failed: %v", err)
	}
	if dirty < 1 || dirty > 2 {
		t.Fatalf("delta dirty = %d, want 1..2", dirty)
	}
	if total != wantTotal {
		t.Fatalf("delta total = %d, want %d", total, wantTotal)
	}

	dw, dh, flags, tiles, err := DecodeTileFrame(delta)
	if err != nil {
		t.Fatalf("DecodeTileFrame(delta) failed: %v", err)
	}
	if dw != w || dh != h || flags != 0 {
		t.Fatalf("delta header = (%dx%d, flags=%#x), want (%dx%d, 0)", dw, dh, flags, w, h)
	}
	if len(tiles) != dirty {
		t.Fatalf("len(tiles) = %d, want %d", len(tiles), dirty)
	}
	if tiles[0].X != 64 || tiles[0].Y != 64 || tiles[0].W != 64 || tiles[0].H != 64 {
		t.Errorf("delta tile[0] = (%d,%d,%d,%d), want (64,64,64,64)",
			tiles[0].X, tiles[0].Y, tiles[0].W, tiles[0].H)
	}
	if len(delta)*5 >= len(keyFrame) {
		t.Errorf("delta frame not >80%% smaller than keyframe: delta=%d key=%d", len(delta), len(keyFrame))
	}
	if !bytes.Equal(keyFrame, keyCopy) {
		t.Errorf("keyFrame slice was mutated by subsequent Encode call")
	}
}

func TestTileQualityChangeResetAndResizeForceKeyframe(t *testing.T) {
	bgrx := makeBGRX(320, 240, 60, 80, 100)
	enc := NewTileEncoder(qualityBalanced)

	if _, _, _, err := enc.Encode(bgrx, 320, 240); err != nil {
		t.Fatalf("initial Encode failed: %v", err)
	}

	// Same quality is a no-op and stays delta-clean.
	enc.SetQuality(qualityBalanced)
	if frame, dirty, _, err := enc.Encode(bgrx, 320, 240); err != nil || frame != nil || dirty != 0 {
		t.Fatalf("SetQuality(same) triggered encode: len=%d dirty=%d err=%v", len(frame), dirty, err)
	}

	// Quality change forces a keyframe.
	enc.SetQuality(qualityFast)
	if enc.Quality() != qualityFast {
		t.Fatalf("Quality() = %d, want %d", enc.Quality(), qualityFast)
	}
	frame, dirty, total, err := enc.Encode(bgrx, 320, 240)
	if err != nil {
		t.Fatalf("Encode after quality change failed: %v", err)
	}
	_, _, flags, _, err := DecodeTileFrame(frame)
	if err != nil {
		t.Fatalf("DecodeTileFrame failed: %v", err)
	}
	if flags != tileFlagKeyframe || dirty != total {
		t.Fatalf("quality change did not emit keyframe: flags=%#x dirty=%d total=%d", flags, dirty, total)
	}

	// Reset forces a keyframe.
	enc.Reset()
	frame, dirty, total, err = enc.Encode(bgrx, 320, 240)
	if err != nil {
		t.Fatalf("Encode after Reset failed: %v", err)
	}
	_, _, flags, _, err = DecodeTileFrame(frame)
	if err != nil {
		t.Fatalf("DecodeTileFrame failed: %v", err)
	}
	if flags != tileFlagKeyframe || dirty != total {
		t.Fatalf("Reset did not emit keyframe: flags=%#x dirty=%d total=%d", flags, dirty, total)
	}

	// Resize forces a keyframe with updated dimensions.
	resized := makeBGRX(400, 200, 10, 120, 90)
	frame, dirty, total, err = enc.Encode(resized, 400, 200)
	if err != nil {
		t.Fatalf("Encode after resize failed: %v", err)
	}
	dw, dh, flags, tiles, err := DecodeTileFrame(frame)
	if err != nil {
		t.Fatalf("DecodeTileFrame(resized) failed: %v", err)
	}
	wantTiles := 7 * 4
	if dw != 400 || dh != 200 || flags != tileFlagKeyframe || dirty != wantTiles || total != wantTiles || len(tiles) != wantTiles {
		t.Fatalf("resize frame got %dx%d flags=%#x dirty=%d total=%d tiles=%d, want 400x200 keyframe %d",
			dw, dh, flags, dirty, total, len(tiles), wantTiles)
	}
}

func TestTileRefusedInputs(t *testing.T) {
	enc := NewTileEncoder(qualityBalanced)
	valid := makeBGRX(64, 64, 1, 2, 3)

	encodeCases := []struct {
		name string
		buf  []byte
		w, h int
		want error
	}{
		{"zero width", valid, 0, 64, errInvalidTileDims},
		{"zero height", valid, 64, 0, errInvalidTileDims},
		{"negative width", valid, -10, 64, errInvalidTileDims},
		{"negative height", valid, 64, -10, errInvalidTileDims},
		{"too wide", valid, maxTileDim + 1, 64, errInvalidTileDims},
		{"too tall", valid, 64, maxTileDim + 1, errInvalidTileDims},
		{"max square overflows uint16 tiles", nil, maxTileDim, maxTileDim, errTooManyTiles},
		{"short buffer", valid[:len(valid)-1], 64, 64, errShortBGRX},
		{"nil buffer", nil, 64, 64, errShortBGRX},
	}
	for _, tc := range encodeCases {
		if _, _, _, err := enc.Encode(tc.buf, tc.w, tc.h); err != tc.want {
			t.Errorf("Encode(%s): got err=%v, want %v", tc.name, err, tc.want)
		}
	}

	goodFrame, _, _, err := enc.Encode(valid, 64, 64)
	if err != nil {
		t.Fatalf("setup Encode failed: %v", err)
	}

	badMagic := append([]byte(nil), goodFrame...)
	copy(badMagic[0:4], "NOPE")

	badReserved := append([]byte(nil), goodFrame...)
	badReserved[5] = 1

	zeroDims := append([]byte(nil), goodFrame...)
	binary.BigEndian.PutUint16(zeroDims[6:8], 0)

	hugeCount := append([]byte(nil), goodFrame[:tileFrameHeaderSize]...)
	binary.BigEndian.PutUint16(hugeCount[10:12], 100)

	oobTile := append([]byte(nil), goodFrame...)
	binary.BigEndian.PutUint16(oobTile[tileFrameHeaderSize+0:tileFrameHeaderSize+2], 32) // x=32, w=64 > 64

	zeroTileW := append([]byte(nil), goodFrame...)
	binary.BigEndian.PutUint16(zeroTileW[tileFrameHeaderSize+4:tileFrameHeaderSize+6], 0)

	zeroJPEGLen := append([]byte(nil), goodFrame[:tileFrameHeaderSize+tileHeaderSize]...)
	binary.BigEndian.PutUint32(zeroJPEGLen[tileFrameHeaderSize+8:tileFrameHeaderSize+12], 0)

	badJPEGLen := append([]byte(nil), goodFrame...)
	binary.BigEndian.PutUint32(badJPEGLen[tileFrameHeaderSize+8:tileFrameHeaderSize+12], uint32(len(goodFrame)))

	trailing := append(append([]byte(nil), goodFrame...), 0xaa)

	decodeCases := []struct {
		name string
		data []byte
	}{
		{"nil", nil},
		{"short header", goodFrame[:11]},
		{"bad magic", badMagic},
		{"nonzero reserved", badReserved},
		{"zero dims", zeroDims},
		{"huge count", hugeCount},
		{"truncated tile header", goodFrame[:tileFrameHeaderSize+5]},
		{"out of bounds rect", oobTile},
		{"zero tile width", zeroTileW},
		{"zero jpeg len", zeroJPEGLen},
		{"truncated jpeg len", badJPEGLen},
		{"truncated jpeg payload", goodFrame[:len(goodFrame)-1]},
		{"trailing byte", trailing},
	}
	for _, tc := range decodeCases {
		if _, _, _, _, err := DecodeTileFrame(tc.data); err == nil {
			t.Errorf("DecodeTileFrame(%s): expected error, got nil", tc.name)
		}
	}
}

func BenchmarkTileEncodeUnchanged1080p(b *testing.B) {
	const w, h = 1920, 1080
	bgrx := makeBGRX(w, h, 40, 80, 120)
	enc := NewTileEncoder(qualityBalanced)
	if _, _, _, err := enc.Encode(bgrx, w, h); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		frame, dirty, _, err := enc.Encode(bgrx, w, h)
		if err != nil {
			b.Fatal(err)
		}
		if frame != nil || dirty != 0 {
			b.Fatalf("expected unchanged frame, got dirty=%d len=%d", dirty, len(frame))
		}
	}
}

func BenchmarkTileEncodeOneTile1080p(b *testing.B) {
	const w, h = 1920, 1080
	bgrx := makeBGRX(w, h, 40, 80, 120)
	enc := NewTileEncoder(qualityBalanced)
	if _, _, _, err := enc.Encode(bgrx, w, h); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var i int
	for b.Loop() {
		fillBGRXRect(bgrx, w, 100, 100, 16, 16, byte(i), byte(i>>8), 200)
		i++
		frame, dirty, _, err := enc.Encode(bgrx, w, h)
		if err != nil {
			b.Fatal(err)
		}
		if dirty != 1 || len(frame) == 0 {
			b.Fatalf("expected 1 dirty tile, got dirty=%d len=%d", dirty, len(frame))
		}
	}
}
