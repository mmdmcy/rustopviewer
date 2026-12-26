package main

// Dirty-tile JPEG delta encoder and wire-format codec in pure Go.
// Frames are split into 64x64 tiles, hashed directly from the BGRX
// capture buffer, and only changed tiles are JPEG-encoded.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"strings"
)

const tileSize = 64

const (
	qualityFast     = 55
	qualityBalanced = 75
	qualityCrisp    = 90
)

const tileMagic = "ROV1"

const tileFlagKeyframe byte = 0x01

const (
	maxTileDim          = 16384
	tileFrameHeaderSize = 12
	tileHeaderSize      = 12
)

var (
	errInvalidTileDims  = errors.New("tiles: invalid frame dimensions")
	errTooManyTiles     = errors.New("tiles: tile count exceeds wire format limit")
	errShortBGRX        = errors.New("tiles: pixel buffer shorter than frame size")
	errTileFrameBad     = errors.New("tiles: invalid frame payload")
	errTileFrameMagic   = errors.New("tiles: invalid frame magic")
	errTileRectBounds   = errors.New("tiles: tile rectangle out of bounds")
	errTileFrameCorrupt = errors.New("tiles: truncated or trailing frame data")
)

func parseQuality(name string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "fast":
		return qualityFast, true
	case "balanced":
		return qualityBalanced, true
	case "crisp":
		return qualityCrisp, true
	default:
		return 0, false
	}
}

func qualityName(q int) string {
	switch {
	case q >= 1 && q <= 65:
		return "fast"
	case q >= 83 && q <= 100:
		return "crisp"
	default:
		return "balanced"
	}
}

func normalizeQuality(q int) int {
	if q < 1 || q > 100 {
		return qualityBalanced
	}
	return q
}

// TileEncoder tracks per-tile hashes for a BGRX screen buffer and emits
// ROV1 binary frames containing either all tiles (keyframe) or only
// tiles whose pixels changed since the previous Encode call.
type TileEncoder struct {
	quality  int
	jpegOpts jpeg.Options
	w, h     int
	needKey  bool
	hashes   []uint64
	tileImg  *image.RGBA
	tileBuf  bytes.Buffer
	frameBuf []byte
}

// NewTileEncoder returns a TileEncoder using quality (1..100). Values
// outside 1..100 default to qualityBalanced.
func NewTileEncoder(quality int) *TileEncoder {
	q := normalizeQuality(quality)
	return &TileEncoder{
		quality:  q,
		jpegOpts: jpeg.Options{Quality: q},
		needKey:  true,
		tileImg:  image.NewRGBA(image.Rect(0, 0, tileSize, tileSize)),
	}
}

// Quality returns the active JPEG quality.
func (e *TileEncoder) Quality() int {
	return e.quality
}

// SetQuality updates the JPEG quality. Invalid values default to
// qualityBalanced. When the effective quality changes, the next Encode
// call emits a keyframe.
func (e *TileEncoder) SetQuality(q int) {
	q = normalizeQuality(q)
	if q != e.quality {
		e.quality = q
		e.jpegOpts.Quality = q
		e.needKey = true
	}
}

// Reset forces the next Encode call to emit a full keyframe.
func (e *TileEncoder) Reset() {
	e.needKey = true
}

// Encode compresses a w*h BGRX frame into an ROV1 wire frame.
// When no tiles changed on a non-keyframe, it returns (nil, 0, totalTiles, nil)
// with zero heap allocations. Returned frame slices are owned by the caller
// and remain valid across subsequent Encode calls.
func (e *TileEncoder) Encode(bgrx []byte, w, h int) (frame []byte, dirtyTiles int, totalTiles int, err error) {
	if w <= 0 || h <= 0 || w > maxTileDim || h > maxTileDim {
		return nil, 0, 0, errInvalidTileDims
	}
	cols := (w + tileSize - 1) / tileSize
	rows := (h + tileSize - 1) / tileSize
	totalTiles = cols * rows
	if totalTiles > math.MaxUint16 {
		return nil, 0, totalTiles, errTooManyTiles
	}
	needBytes := int64(w) * int64(h) * 4
	if int64(len(bgrx)) < needBytes {
		return nil, 0, 0, errShortBGRX
	}

	keyframe := e.needKey || w != e.w || h != e.h || len(e.hashes) != totalTiles
	if len(e.hashes) != totalTiles {
		e.hashes = make([]uint64, totalTiles)
	}

	stride := w * 4
	idx := 0
	for gy := 0; gy < rows; gy++ {
		y := gy * tileSize
		th := min(tileSize, h-y)
		for gx := 0; gx < cols; gx++ {
			x := gx * tileSize
			tw := min(tileSize, w-x)

			sum := hashTile(bgrx, stride, x, y, tw, th)
			if !keyframe && e.hashes[idx] == sum {
				idx++
				continue
			}

			if dirtyTiles == 0 {
				var zeroHdr [tileFrameHeaderSize]byte
				e.frameBuf = append(e.frameBuf[:0], zeroHdr[:]...)
			}
			if err := e.appendEncodedTile(bgrx, stride, x, y, tw, th); err != nil {
				e.needKey = true
				return nil, 0, totalTiles, err
			}
			e.hashes[idx] = sum
			dirtyTiles++
			idx++
		}
	}

	if dirtyTiles == 0 {
		return nil, 0, totalTiles, nil
	}

	var flags byte
	if keyframe {
		flags = tileFlagKeyframe
	}
	copy(e.frameBuf[0:4], tileMagic)
	e.frameBuf[4] = flags
	e.frameBuf[5] = 0
	binary.BigEndian.PutUint16(e.frameBuf[6:8], uint16(w))
	binary.BigEndian.PutUint16(e.frameBuf[8:10], uint16(h))
	binary.BigEndian.PutUint16(e.frameBuf[10:12], uint16(dirtyTiles))

	e.w = w
	e.h = h
	e.needKey = false

	out := make([]byte, len(e.frameBuf))
	copy(out, e.frameBuf)
	return out, dirtyTiles, totalTiles, nil
}

func (e *TileEncoder) appendEncodedTile(bgrx []byte, stride, x, y, tw, th int) error {
	dstStride := e.tileImg.Stride
	dstPix := e.tileImg.Pix
	rowBytes := tw * 4
	for row := 0; row < th; row++ {
		srcOff := (y+row)*stride + x*4
		dstOff := row * dstStride
		srcRow := bgrx[srcOff : srcOff+rowBytes]
		dstRow := dstPix[dstOff : dstOff+rowBytes]
		for i := 0; i < len(srcRow); i += 4 {
			dstRow[i] = srcRow[i+2]
			dstRow[i+1] = srcRow[i+1]
			dstRow[i+2] = srcRow[i]
			dstRow[i+3] = 0xff
		}
	}

	// Reuse the single backing RGBA image by adjusting its visible bounds.
	e.tileImg.Rect.Max.X = tw
	e.tileImg.Rect.Max.Y = th

	e.tileBuf.Reset()
	if err := jpeg.Encode(&e.tileBuf, e.tileImg, &e.jpegOpts); err != nil {
		return fmt.Errorf("tiles: encode %dx%d tile at (%d,%d): %w", tw, th, x, y, err)
	}
	jpegBytes := e.tileBuf.Bytes()
	if uint64(len(jpegBytes)) > math.MaxUint32 {
		return fmt.Errorf("tiles: encoded tile too large: %d bytes", len(jpegBytes))
	}

	var hdr [tileHeaderSize]byte
	binary.BigEndian.PutUint16(hdr[0:2], uint16(x))
	binary.BigEndian.PutUint16(hdr[2:4], uint16(y))
	binary.BigEndian.PutUint16(hdr[4:6], uint16(tw))
	binary.BigEndian.PutUint16(hdr[6:8], uint16(th))
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(jpegBytes)))

	e.frameBuf = append(e.frameBuf, hdr[:]...)
	e.frameBuf = append(e.frameBuf, jpegBytes...)
	return nil
}

// hashTile computes a fast 64-bit FNV-1a-style hash over a tile's BGRX rows
// without allocating.
func hashTile(bgrx []byte, stride, x, y, tw, th int) uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	rowBytes := tw * 4
	for row := 0; row < th; row++ {
		off := (y+row)*stride + x*4
		r := bgrx[off : off+rowBytes]
		i := 0
		for ; i+8 <= len(r); i += 8 {
			h ^= binary.LittleEndian.Uint64(r[i:])
			h *= prime64
			h ^= h >> 32
		}
		for ; i < len(r); i++ {
			h ^= uint64(r[i])
			h *= prime64
		}
	}
	return h
}

// DecodedTile holds one tile's geometry and JPEG payload extracted from
// an ROV1 wire frame.
type DecodedTile struct {
	X, Y, W, H int
	JPEG       []byte
}

// DecodeTileFrame parses and bounds-checks an ROV1 wire frame.
// Returned tile JPEG slices alias frame.
func DecodeTileFrame(frame []byte) (w, h int, flags byte, tiles []DecodedTile, err error) {
	if len(frame) < tileFrameHeaderSize {
		return 0, 0, 0, nil, errTileFrameCorrupt
	}
	if string(frame[0:4]) != tileMagic {
		return 0, 0, 0, nil, errTileFrameMagic
	}
	flags = frame[4]
	if frame[5] != 0 {
		return 0, 0, 0, nil, errTileFrameBad
	}
	w = int(binary.BigEndian.Uint16(frame[6:8]))
	h = int(binary.BigEndian.Uint16(frame[8:10]))
	count := int(binary.BigEndian.Uint16(frame[10:12]))
	if w <= 0 || h <= 0 || w > maxTileDim || h > maxTileDim {
		return 0, 0, 0, nil, errInvalidTileDims
	}
	if count > (len(frame)-tileFrameHeaderSize)/tileHeaderSize {
		return 0, 0, 0, nil, errTileFrameCorrupt
	}

	tiles = make([]DecodedTile, 0, count)
	off := tileFrameHeaderSize
	for i := 0; i < count; i++ {
		if off+tileHeaderSize > len(frame) {
			return 0, 0, 0, nil, errTileFrameCorrupt
		}
		tx := int(binary.BigEndian.Uint16(frame[off : off+2]))
		ty := int(binary.BigEndian.Uint16(frame[off+2 : off+4]))
		tw := int(binary.BigEndian.Uint16(frame[off+4 : off+6]))
		th := int(binary.BigEndian.Uint16(frame[off+6 : off+8]))
		jlen := binary.BigEndian.Uint32(frame[off+8 : off+12])
		off += tileHeaderSize

		if tw <= 0 || th <= 0 || tx+tw > w || ty+th > h {
			return 0, 0, 0, nil, errTileRectBounds
		}
		if jlen == 0 || uint64(jlen) > uint64(len(frame)-off) {
			return 0, 0, 0, nil, errTileFrameCorrupt
		}
		end := off + int(jlen)
		tiles = append(tiles, DecodedTile{
			X:    tx,
			Y:    ty,
			W:    tw,
			H:    th,
			JPEG: frame[off:end],
		})
		off = end
	}
	if off != len(frame) {
		return 0, 0, 0, nil, errTileFrameCorrupt
	}
	return w, h, flags, tiles, nil
}
