package main

// A clipboard through host commands: on a Mac, macOS's own pbpaste/pbcopy
// for text and one-shot osascript invocations for PNG images and file URLs
// (only on demand, never polled in the background). Never logged.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"
)

// Pasteboard runs Paste to read text, Copy to set text, and optionally
// Script (osascript on macOS) for PNG images and file lists.
type Pasteboard struct {
	Paste, Copy []string
	Script      []string // e.g. ["/usr/bin/osascript"]; empty disables image/file calls
	Env         []string // added to the environment: the commands' text encoding
}

// macPasteboard is macOS's own; LANG makes pbcopy/pbpaste speak UTF-8.
var macPasteboard = Pasteboard{
	Paste:  []string{"/usr/bin/pbpaste"},
	Copy:   []string{"/usr/bin/pbcopy"},
	Script: []string{"/usr/bin/osascript"},
	Env:    []string{"LANG=en_US.UTF-8", "LC_CTYPE=en_US.UTF-8"},
}

func (p Pasteboard) run(args []string, input []byte, output *limitedBuffer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = append(os.Environ(), p.Env...)
	cmd.Stdin = bytes.NewReader(input)
	var errs limitedBuffer
	errs.limit = 512
	cmd.Stderr = &errs
	if output != nil {
		cmd.Stdout = output
	}
	err := cmd.Run()
	switch {
	case output != nil && output.over:
		return errClipboardTooBig
	case ctx.Err() != nil:
		return errClipboardTimeout
	case err != nil:
		why := strings.TrimSpace(errs.String())
		if why == "" {
			why = err.Error()
		}
		return fmt.Errorf("%s: %s", args[0], why)
	}
	return nil
}

// SetText makes text the clipboard's.
func (p Pasteboard) SetText(text string) error {
	if len(text) > maxClipboard {
		return errClipboardTooBig
	}
	return p.run(p.Copy, []byte(strings.ReplaceAll(text, "\r\n", "\n")), nil)
}

// Text is the clipboard's text, "" when it holds none.
func (p Pasteboard) Text() (string, error) {
	out := limitedBuffer{limit: maxClipboard}
	if err := p.run(p.Paste, nil, &out); err != nil {
		return "", err
	}
	text := out.String()
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "\uFFFD")
	}
	return text, nil
}

// SetImage places a PNG image on the pasteboard via osascript.
func (p Pasteboard) SetImage(pngData []byte) error {
	if err := validatePNG(pngData); err != nil {
		return err
	}
	if len(p.Script) == 0 {
		return errors.New("image clipboard is not configured on this host")
	}
	tmp, err := os.CreateTemp("", "rov-clip-*.png")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(pngData); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	args := append([]string{}, p.Script...)
	args = append(args,
		"-e", "on run argv",
		"-e", "set the clipboard to (read (POSIX file (item 1 of argv)) as «class PNGf»)",
		"-e", "end run",
		"--", tmpPath,
	)
	return p.run(args, nil, nil)
}

// Image reads a PNG image from the pasteboard, returning nil when it holds none.
func (p Pasteboard) Image() ([]byte, error) {
	if len(p.Script) == 0 {
		return nil, nil
	}
	tmp, err := os.CreateTemp("", "rov-clip-out-*.png")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpPath)

	args := append([]string{}, p.Script...)
	args = append(args,
		"-e", "on run argv",
		"-e", "try",
		"-e", "set imgData to (the clipboard as «class PNGf»)",
		"-e", "on error",
		"-e", `return "none"`,
		"-e", "end try",
		"-e", "set f to open for access (POSIX file (item 1 of argv)) with write permission",
		"-e", "set eof of f to 0",
		"-e", "write imgData to f",
		"-e", "close access f",
		"-e", `return "ok"`,
		"-e", "end run",
		"--", tmpPath,
	)
	out := limitedBuffer{limit: 64}
	if err := p.run(args, nil, &out); err != nil {
		return nil, err
	}
	if strings.TrimSpace(out.String()) != "ok" {
		return nil, nil
	}
	info, err := os.Stat(tmpPath)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxClipboardImage {
		return nil, errImageTooBig
	}
	data, err := os.ReadFile(tmpPath)
	if err != nil {
		return nil, err
	}
	if err := validatePNG(data); err != nil {
		return nil, nil
	}
	return data, nil
}

// SetFiles places local file paths on the macOS pasteboard as real NSURLs.
func (p Pasteboard) SetFiles(paths []string) error {
	var clean []string
	for _, s := range paths {
		if s != "" {
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		return errors.New("no files to place on the clipboard")
	}
	if len(p.Script) == 0 {
		return errors.New("file clipboard is not configured on this host")
	}
	const jxa = `function run(argv) {
ObjC.import('AppKit');
var pb = $.NSPasteboard.generalPasteboard;
pb.clearContents();
var urls = $.NSMutableArray.array;
for (var i = 0; i < argv.length; i++) {
  urls.addObject($.NSURL.fileURLWithPath(argv[i]));
}
if (!pb.writeObjects(urls)) throw new Error('writeObjects failed');
}`
	args := append([]string{}, p.Script...)
	args = append(args, "-l", "JavaScript", "-e", jxa, "--")
	args = append(args, clean...)
	return p.run(args, nil, nil)
}

// Files returns local regular file paths currently on the macOS pasteboard,
// queried on demand in a short-lived subprocess.
func (p Pasteboard) Files() ([]string, error) {
	if len(p.Script) == 0 {
		return nil, nil
	}
	const jxa = `function run() {
ObjC.import('AppKit');
var pb = $.NSPasteboard.generalPasteboard;
var list = pb.propertyListForType('NSFilenamesPboardType');
if (!list || list.isNil()) return '';
var out = [];
for (var i = 0; i < list.count; i++) {
  out.push(ObjC.unwrap(list.objectAtIndex(i)));
}
return out.join('\n');
}`
	args := append([]string{}, p.Script...)
	args = append(args, "-l", "JavaScript", "-e", jxa)
	out := limitedBuffer{limit: maxClipboard}
	if err := p.run(args, nil, &out); err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(out.String())
	if raw == "" {
		return nil, nil
	}
	return filterRegularFiles(strings.Split(raw, "\n")), nil
}

// limitedBuffer keeps up to limit bytes and notes whether more came. Its
// only writer is Write (a bytes.Buffer inside would bring ReadFrom, which
// io.Copy would use instead).
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); len(p) > room {
		b.over = true
		b.buf.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) String() string { return b.buf.String() }

var (
	_ Clipboard      = Pasteboard{}
	_ ImageClipboard = Pasteboard{}
	_ FileClipboard  = Pasteboard{}
)
