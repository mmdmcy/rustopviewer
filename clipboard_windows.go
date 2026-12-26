package main

// The Windows clipboard: CF_UNICODETEXT for text, CF_DIB + registered PNG
// for images, and CF_HDROP for local files. Windows keeps what we put on
// the clipboard after RustOp Viewer ends. Never logged.

import (
	"errors"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

var (
	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procEmptyClipboard             = user32.NewProc("EmptyClipboard")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procSetClipboardData           = user32.NewProc("SetClipboardData")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	procRegisterClipboardFormat    = user32.NewProc("RegisterClipboardFormatW")

	procGlobalAlloc   = kernel32.NewProc("GlobalAlloc")
	procGlobalFree    = kernel32.NewProc("GlobalFree")
	procGlobalLock    = kernel32.NewProc("GlobalLock")
	procGlobalUnlock  = kernel32.NewProc("GlobalUnlock")
	procGlobalSize    = kernel32.NewProc("GlobalSize")
	procRtlMoveMemory = kernel32.NewProc("RtlMoveMemory")
)

const (
	cfDIB         = 8
	cfUnicodeText = 13
	cfHDrop       = 15
	gmemMoveable  = 0x0002
)

var (
	errClipboardBusy = errors.New("another program holds the Windows clipboard open; try again")
	pngFormatOnce    sync.Once
	pngFormatID      uintptr
)

func winPNGFormat() uintptr {
	pngFormatOnce.Do(func() {
		name, err := syscall.UTF16PtrFromString("PNG")
		if err == nil {
			r, _, _ := procRegisterClipboardFormat.Call(uintptr(unsafe.Pointer(name)))
			pngFormatID = r
		}
	})
	return pngFormatID
}

type winClipboard struct{}

// withClipboard opens the clipboard for this thread (another program may
// hold it for a moment), runs f and closes it.
func withClipboard(f func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for try := 0; ; try++ {
		if r, _, _ := procOpenClipboard.Call(0); r != 0 {
			break
		}
		if try == 20 {
			return errClipboardBusy
		}
		time.Sleep(25 * time.Millisecond)
	}
	defer procCloseClipboard.Call()
	return f()
}

func setGlobalClipboard(format uintptr, data []byte) error {
	if len(data) == 0 {
		return errors.New("empty clipboard payload")
	}
	size := uintptr(len(data))
	h, _, err := procGlobalAlloc.Call(gmemMoveable, size)
	if h == 0 {
		return clipboardCallError("allocate the clipboard's memory", err)
	}
	p, _, err := procGlobalLock.Call(h)
	if p == 0 {
		procGlobalFree.Call(h)
		return clipboardCallError("lock the clipboard's memory", err)
	}
	procRtlMoveMemory.Call(p, uintptr(unsafe.Pointer(&data[0])), size)
	procGlobalUnlock.Call(h)
	if r, _, err := procSetClipboardData.Call(format, h); r == 0 {
		procGlobalFree.Call(h) // still ours: Windows took nothing
		return clipboardCallError("set the clipboard", err)
	}
	return nil
}

func readGlobalClipboard(format uintptr, limit uintptr, tooBigErr error) ([]byte, error) {
	if r, _, _ := procIsClipboardFormatAvailable.Call(format); r == 0 {
		return nil, nil
	}
	h, _, err := procGetClipboardData.Call(format)
	if h == 0 {
		return nil, clipboardCallError("read the clipboard", err)
	}
	p, _, err := procGlobalLock.Call(h)
	if p == 0 {
		return nil, clipboardCallError("lock the clipboard's memory", err)
	}
	defer procGlobalUnlock.Call(h)
	size, _, _ := procGlobalSize.Call(h)
	if size == 0 {
		return nil, nil
	}
	if size > limit {
		return nil, tooBigErr
	}
	buf := make([]byte, size)
	procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&buf[0])), p, size)
	return buf, nil
}

// SetText makes text the host's clipboard, its lines ending in CRLF as
// Windows programs expect.
func (winClipboard) SetText(text string) error {
	if len(text) > maxClipboard {
		return errClipboardTooBig
	}
	units := utf16.Encode([]rune(windowsLines(text)))
	units = append(units, 0)
	size := uintptr(len(units) * 2)
	return withClipboard(func() error {
		if r, _, err := procEmptyClipboard.Call(); r == 0 {
			return clipboardCallError("empty the clipboard", err)
		}
		h, _, err := procGlobalAlloc.Call(gmemMoveable, size)
		if h == 0 {
			return clipboardCallError("allocate the clipboard's memory", err)
		}
		p, _, err := procGlobalLock.Call(h)
		if p == 0 {
			procGlobalFree.Call(h)
			return clipboardCallError("lock the clipboard's memory", err)
		}
		procRtlMoveMemory.Call(p, uintptr(unsafe.Pointer(&units[0])), size)
		procGlobalUnlock.Call(h)
		if r, _, err := procSetClipboardData.Call(cfUnicodeText, h); r == 0 {
			procGlobalFree.Call(h) // still ours: Windows took nothing
			return clipboardCallError("set the clipboard", err)
		}
		return nil
	})
}

// Text returns the host clipboard's text with lines ending in LF; "" when
// it holds no text.
func (winClipboard) Text() (string, error) {
	var text string
	err := withClipboard(func() error {
		if r, _, _ := procIsClipboardFormatAvailable.Call(cfUnicodeText); r == 0 {
			return nil // empty, or an image or files
		}
		h, _, err := procGetClipboardData.Call(cfUnicodeText)
		if h == 0 {
			return clipboardCallError("read the clipboard", err)
		}
		p, _, err := procGlobalLock.Call(h)
		if p == 0 {
			return clipboardCallError("lock the clipboard's memory", err)
		}
		defer procGlobalUnlock.Call(h)
		size, _, _ := procGlobalSize.Call(h)
		// Each byte of the UTF-8 text is at most two of UTF-16, or four
		// for a line end (CR LF); a program's memory may run on past the
		// text's NUL.
		limit := uintptr(4*maxClipboard + 2)
		units := make([]uint16, min(size, limit)/2)
		if len(units) > 0 {
			procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&units[0])), p, uintptr(len(units)*2))
		}
		var tooBig bool
		text, tooBig = fromUTF16(units, size > limit)
		if tooBig {
			return errClipboardTooBig
		}
		return nil
	})
	return text, err
}

// SetImage places a PNG image on the Windows clipboard as both CF_DIB
// (for universal compatibility) and registered "PNG" (for transparency).
func (winClipboard) SetImage(pngData []byte) error {
	dib, err := pngToDIB(pngData)
	if err != nil {
		return err
	}
	return withClipboard(func() error {
		if r, _, err := procEmptyClipboard.Call(); r == 0 {
			return clipboardCallError("empty the clipboard", err)
		}
		if err := setGlobalClipboard(cfDIB, dib); err != nil {
			return err
		}
		if fmtID := winPNGFormat(); fmtID != 0 {
			_ = setGlobalClipboard(fmtID, pngData)
		}
		return nil
	})
}

// Image returns the Windows clipboard's image as PNG, or nil when it holds none.
func (winClipboard) Image() ([]byte, error) {
	var pngData []byte
	err := withClipboard(func() error {
		if fmtID := winPNGFormat(); fmtID != 0 {
			data, err := readGlobalClipboard(fmtID, maxClipboardImage, errImageTooBig)
			if err != nil {
				return err
			}
			if len(data) > 0 && validatePNG(data) == nil {
				pngData = data
				return nil
			}
		}
		dib, err := readGlobalClipboard(cfDIB, maxDIBPixels*4+dibHeaderSize+1024, errImageTooBig)
		if err != nil || len(dib) == 0 {
			return err
		}
		out, err := dibToPNG(dib)
		if err != nil {
			return nil // unsupported DIB format: treat as no image
		}
		pngData = out
		return nil
	})
	return pngData, err
}

// SetFiles places local file paths on the Windows clipboard as CF_HDROP.
func (winClipboard) SetFiles(paths []string) error {
	var clean []string
	for _, p := range paths {
		if p != "" {
			clean = append(clean, p)
		}
	}
	if len(clean) == 0 {
		return errors.New("no files to place on the clipboard")
	}
	payload := encodeDropFiles(clean)
	return withClipboard(func() error {
		if r, _, err := procEmptyClipboard.Call(); r == 0 {
			return clipboardCallError("empty the clipboard", err)
		}
		return setGlobalClipboard(cfHDrop, payload)
	})
}

// Files returns existing regular file paths on the Windows clipboard, or nil.
func (winClipboard) Files() ([]string, error) {
	var paths []string
	err := withClipboard(func() error {
		raw, err := readGlobalClipboard(cfHDrop, maxClipboard, errClipboardTooBig)
		if err != nil || len(raw) == 0 {
			return err
		}
		paths = filterRegularFiles(decodeDropFiles(raw))
		return nil
	})
	return paths, err
}

func clipboardCallError(what string, err error) error {
	if errno, ok := err.(syscall.Errno); ok && errno != 0 {
		return errors.New("Windows could not " + what + ": " + errno.Error())
	}
	return errors.New("Windows could not " + what)
}

var (
	_ Clipboard      = winClipboard{}
	_ ImageClipboard = winClipboard{}
	_ FileClipboard  = winClipboard{}
)
