//go:build !windows

// The fake pasteboard commands are shell scripts.

package main

import (
	"bytes"
	"errors"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A pasteboard whose commands keep the text in a file, as pbcopy and
// pbpaste keep it on macOS's pasteboard.
func filePasteboard(t *testing.T) (Pasteboard, string) {
	file := filepath.Join(t.TempDir(), "board")
	return Pasteboard{
		Paste: []string{"/bin/sh", "-c", `cat "$BOARD" 2>/dev/null; true`},
		Copy:  []string{"/bin/sh", "-c", `cat > "$BOARD"`},
		Env:   []string{"BOARD=" + file},
	}, file
}

func TestPasteboardBothWays(t *testing.T) {
	p, file := filePasteboard(t)
	if text, err := p.Text(); err != nil || text != "" {
		t.Fatalf("empty board: %q, %v", text, err)
	}
	if err := p.SetText("héllo ✓\r\nline two"); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(file); string(data) != "héllo ✓\nline two" {
		t.Fatalf("the board holds %q (lines must end in \\n on the host)", data)
	}
	if text, err := p.Text(); err != nil || text != "héllo ✓\nline two" {
		t.Fatalf("read back %q, %v", text, err)
	}
}

func TestPasteboardRefuses(t *testing.T) {
	p, file := filePasteboard(t)
	big := strings.Repeat("x", maxClipboard+1)
	if err := p.SetText(big); !errors.Is(err, errClipboardTooBig) {
		t.Errorf("more than 1 MB was taken: %v", err)
	}
	os.WriteFile(file, []byte(big), 0o600)
	if _, err := p.Text(); !errors.Is(err, errClipboardTooBig) {
		t.Errorf("more than 1 MB came back: %v", err)
	}
	os.WriteFile(file, []byte{'o', 'k', 0xff}, 0o600)
	if text, err := p.Text(); err != nil || text != "ok�" {
		t.Errorf("text that is not UTF-8: %q, %v", text, err)
	}
	broken := Pasteboard{Paste: []string{"/bin/sh", "-c", "echo 'no pasteboard here' >&2; exit 1"}}
	if _, err := broken.Text(); err == nil || !strings.Contains(err.Error(), "no pasteboard here") {
		t.Errorf("a failing command's own words are lost: %v", err)
	}
}

func TestPasteboardImagesAndFilesWithFakeScript(t *testing.T) {
	dir := t.TempDir()
	imgStore := filepath.Join(dir, "clip.png")
	filesStore := filepath.Join(dir, "clip.files")
	fakeScript := filepath.Join(dir, "fake-osascript.sh")
	scriptBody := `#!/bin/sh
set -eu
mode=""
for arg in "$@"; do
  case "$arg" in
    *"set the clipboard to"*) mode="set-img" ;;
    *"set imgData to"*) mode="get-img" ;;
    *"writeObjects"*) mode="set-files" ;;
    *"NSFilenamesPboardType"*) mode="get-files" ;;
  esac
done
# Extract args after "--"
after=0
set_args=""
case "$mode" in
  set-img)
    for arg in "$@"; do
      if [ "$after" = 1 ]; then cp "$arg" "$IMG_STORE"; exit 0; fi
      if [ "$arg" = "--" ]; then after=1; fi
    done
    exit 1
    ;;
  get-img)
    if [ ! -s "$IMG_STORE" ]; then echo "none"; exit 0; fi
    for arg in "$@"; do
      if [ "$after" = 1 ]; then cp "$IMG_STORE" "$arg"; echo "ok"; exit 0; fi
      if [ "$arg" = "--" ]; then after=1; fi
    done
    exit 1
    ;;
  set-files)
    : > "$FILES_STORE"
    for arg in "$@"; do
      if [ "$after" = 1 ]; then printf '%s\n' "$arg" >> "$FILES_STORE"; fi
      if [ "$arg" = "--" ]; then after=1; fi
    done
    ;;
  get-files)
    cat "$FILES_STORE" 2>/dev/null || true
    ;;
esac
`
	if err := os.WriteFile(fakeScript, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}
	p := Pasteboard{
		Script: []string{fakeScript},
		Env:    []string{"IMG_STORE=" + imgStore, "FILES_STORE=" + filesStore},
	}

	// Empty pasteboard returns nil image and nil files.
	if img, err := p.Image(); err != nil || img != nil {
		t.Fatalf("empty image: len=%d err=%v", len(img), err)
	}
	if files, err := p.Files(); err != nil || len(files) != 0 {
		t.Fatalf("empty files: %v err=%v", files, err)
	}

	// PNG roundtrip.
	pngBytes := makeTestPNG(t, 2, 2, color.NRGBA{R: 1, G: 2, B: 3, A: 255})
	if err := p.SetImage(pngBytes); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Image(); err != nil || !bytes.Equal(got, pngBytes) {
		t.Fatalf("image roundtrip: len=%d err=%v", len(got), err)
	}

	// File list roundtrip (including spaces in filename).
	sample := filepath.Join(dir, "my doc.pdf")
	os.WriteFile(sample, []byte("pdf"), 0o600)
	if err := p.SetFiles([]string{sample}); err != nil {
		t.Fatal(err)
	}
	gotFiles, err := p.Files()
	if err != nil || len(gotFiles) != 1 || gotFiles[0] != sample {
		t.Fatalf("files roundtrip: %v err=%v", gotFiles, err)
	}
}
