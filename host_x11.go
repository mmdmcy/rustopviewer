//go:build !windows && !darwin

package main

import (
	"errors"
	"fmt"
	"os"
)

// On Linux the viewer listens on a private socket by default, and runs
// where it is started: an SSH session reaches the X display with its
// cookie, or the Wayland compositor through its socket.
const (
	defaultListen = ""
	socketsWork   = true
)

// openHostFor opens the desktop to show. With --backend auto (the
// default): Wayland when a compositor is named (--wayland-display or
// $WAYLAND_DISPLAY), X11 when a display is (--display or $DISPLAY), else
// the Wayland compositor running in $XDG_RUNTIME_DIR (an SSH session has
// neither variable), else X11 on :0.
func openHostFor(o serveOptions) (Screen, Clipboard, func(), string, error) {
	switch o.backend {
	case "x11":
		return openX11(o.display)
	case "wayland":
		socket, err := findWaylandSocket(o.waylandDisplay)
		if err != nil {
			return nil, nil, nil, "", err
		}
		return openWayland(socket, o.output)
	case "", "auto":
	default:
		return nil, nil, nil, "", fmt.Errorf("--backend is auto, wayland or x11, not %q", o.backend)
	}
	if o.waylandDisplay != "" {
		socket, err := findWaylandSocket(o.waylandDisplay)
		if err != nil {
			return nil, nil, nil, "", err
		}
		return openWayland(socket, o.output)
	}
	if o.displaySet {
		return openX11(o.display)
	}
	socket, werr := findWaylandSocket("")
	if werr == nil {
		return openWayland(socket, o.output)
	}
	screen, clip, closeHost, name, err := openX11(o.display)
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("%v; and X11: %v", werr, err)
	}
	return screen, clip, closeHost, name, nil
}

// openX11 opens an X display: the screen, mouse and keyboard on one
// connection, the clipboard on a second (off, with a message, when that
// fails).
func openX11(display string) (Screen, Clipboard, func(), string, error) {
	name := "X11 display " + display
	screen, err := DialX11(display)
	if err != nil {
		return nil, nil, nil, "", err
	}
	c, err := DialClipboard(display)
	if err != nil {
		fmt.Fprintln(os.Stderr, "rustopviewer: clipboard off:", err)
		return screen, nil, func() { screen.Close() }, name, nil
	}
	return screen, c, func() { c.Close(); screen.Close() }, name, nil
}

func serveElsewhere(serveOptions) (bool, error) { return false, nil }

func platformCommand(name string, _ []string) error {
	if name == "host" {
		return errors.New("host is the Windows desktop's side of serve")
	}
	return fmt.Errorf("%s is for Windows and macOS hosts; on Linux nothing needs installing: an SSH session runs rustopviewer serve", name)
}
