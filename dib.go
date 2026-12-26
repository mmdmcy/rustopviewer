package main

// PNG <-> Windows CF_DIB (BITMAPINFOHEADER) conversion in pure Go so the
// Windows clipboard can share images with every Windows app without cgo or
// third-party packages, and so it is tested on every platform.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/png"
	"math/bits"
)

const (
	dibHeaderSize = 40
	biRGB         = 0
	biBitfields   = 3
	maxDIBPixels  = 64_000_000 // ~256 MB uncompressed 32-bit safety cap
)

// pngToDIB decodes a PNG into a bottom-up 32-bit BI_RGB CF_DIB payload.
func pngToDIB(pngData []byte) ([]byte, error) {
	if err := validatePNG(pngData); err != nil {
		return nil, err
	}
	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		return nil, errImageInvalid
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 || w > maxImageDimension || h > maxImageDimension || int64(w)*int64(h) > maxDIBPixels {
		return nil, errImageInvalid
	}
	pixBytes := w * h * 4
	out := make([]byte, dibHeaderSize+pixBytes)
	binary.LittleEndian.PutUint32(out[0:4], dibHeaderSize)
	binary.LittleEndian.PutUint32(out[4:8], uint32(int32(w)))
	binary.LittleEndian.PutUint32(out[8:12], uint32(int32(h))) // positive = bottom-up
	binary.LittleEndian.PutUint16(out[12:14], 1)               // biPlanes
	binary.LittleEndian.PutUint16(out[14:16], 32)              // biBitCount
	binary.LittleEndian.PutUint32(out[16:20], biRGB)           // biCompression
	binary.LittleEndian.PutUint32(out[20:24], uint32(pixBytes))

	dst := out[dibHeaderSize:]
	for y := 0; y < h; y++ {
		srcY := b.Min.Y + (h - 1 - y)
		row := dst[y*w*4 : (y+1)*w*4]
		for x := 0; x < w; x++ {
			r16, g16, b16, a16 := img.At(b.Min.X+x, srcY).RGBA()
			i := x * 4
			row[i+0] = uint8(b16 >> 8)
			row[i+1] = uint8(g16 >> 8)
			row[i+2] = uint8(r16 >> 8)
			row[i+3] = uint8(a16 >> 8)
		}
	}
	return out, nil
}

// dibToPNG converts a 24-bit or 32-bit BI_RGB/BI_BITFIELDS CF_DIB payload
// into PNG bytes.
func dibToPNG(dib []byte) ([]byte, error) {
	if len(dib) < dibHeaderSize {
		return nil, errors.New("short DIB header")
	}
	hdrSize := int(binary.LittleEndian.Uint32(dib[0:4]))
	if hdrSize < dibHeaderSize || hdrSize > len(dib) {
		return nil, errors.New("invalid DIB header size")
	}
	w := int(int32(binary.LittleEndian.Uint32(dib[4:8])))
	rawH := int(int32(binary.LittleEndian.Uint32(dib[8:12])))
	topDown := rawH < 0
	h := rawH
	if h < 0 {
		h = -h
	}
	if w <= 0 || h <= 0 || w > maxImageDimension || h > maxImageDimension || int64(w)*int64(h) > maxDIBPixels {
		return nil, errors.New("unsupported DIB dimensions")
	}
	bpp := int(binary.LittleEndian.Uint16(dib[14:16]))
	comp := binary.LittleEndian.Uint32(dib[16:20])
	clrUsed := int(binary.LittleEndian.Uint32(dib[32:36]))

	pixOffset := hdrSize
	var rMask, gMask, bMask, aMask uint32
	switch {
	case bpp == 32 && comp == biRGB:
		rMask, gMask, bMask, aMask = 0x00ff0000, 0x0000ff00, 0x000000ff, 0xff000000
		if clrUsed > 0 {
			pixOffset += clrUsed * 4
		}
	case bpp == 32 && comp == biBitfields:
		if hdrSize == dibHeaderSize {
			if len(dib) < hdrSize+12 {
				return nil, errors.New("short DIB bitfields")
			}
			rMask = binary.LittleEndian.Uint32(dib[40:44])
			gMask = binary.LittleEndian.Uint32(dib[44:48])
			bMask = binary.LittleEndian.Uint32(dib[48:52])
			pixOffset += 12
		} else if hdrSize >= 56 {
			rMask = binary.LittleEndian.Uint32(dib[40:44])
			gMask = binary.LittleEndian.Uint32(dib[44:48])
			bMask = binary.LittleEndian.Uint32(dib[48:52])
			aMask = binary.LittleEndian.Uint32(dib[52:56])
		} else {
			return nil, errors.New("unsupported DIB bitfields header")
		}
	case bpp == 24 && comp == biRGB:
		if clrUsed > 0 {
			pixOffset += clrUsed * 4
		}
	default:
		return nil, errors.New("unsupported DIB pixel format")
	}

	stride := ((w*bpp + 31) / 32) * 4
	if pixOffset < hdrSize || pixOffset+stride*h > len(dib) {
		return nil, errors.New("short DIB pixel data")
	}
	src := dib[pixOffset:]
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	anyAlpha := false

	for y := 0; y < h; y++ {
		dstY := y
		if !topDown {
			dstY = h - 1 - y
		}
		srcRow := src[y*stride : y*stride+stride]
		dstRow := img.Pix[dstY*img.Stride : dstY*img.Stride+w*4]
		if bpp == 24 {
			for x := 0; x < w; x++ {
				si, di := x*3, x*4
				dstRow[di+0] = srcRow[si+2]
				dstRow[di+1] = srcRow[si+1]
				dstRow[di+2] = srcRow[si+0]
				dstRow[di+3] = 0xff
			}
			anyAlpha = true
		} else {
			for x := 0; x < w; x++ {
				px := binary.LittleEndian.Uint32(srcRow[x*4 : x*4+4])
				di := x * 4
				dstRow[di+0] = extractMask(px, rMask)
				dstRow[di+1] = extractMask(px, gMask)
				dstRow[di+2] = extractMask(px, bMask)
				a := uint8(0xff)
				if aMask != 0 {
					a = extractMask(px, aMask)
				}
				if a != 0 {
					anyAlpha = true
				}
				dstRow[di+3] = a
			}
		}
	}
	// Many Windows apps leave the alpha byte 0 in 32-bit BI_RGB screenshots.
	if !anyAlpha {
		for i := 3; i < len(img.Pix); i += 4 {
			img.Pix[i] = 0xff
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	if buf.Len() > maxClipboardImage {
		return nil, errImageTooBig
	}
	return buf.Bytes(), nil
}

func extractMask(px, mask uint32) uint8 {
	if mask == 0 {
		return 0
	}
	shift := bits.TrailingZeros32(mask)
	v := (px & mask) >> shift
	width := bits.OnesCount32(mask)
	switch {
	case width == 8:
		return uint8(v)
	case width > 8:
		return uint8(v >> (width - 8))
	default:
		maxV := uint32((1 << width) - 1)
		return uint8((v * 255) / maxV)
	}
}
