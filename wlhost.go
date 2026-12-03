//go:build linux

package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// findWaylandSocket finds a compositor's socket: the one named (a name
// in the runtime folder, or a path), or else the newest wayland-* socket
// in the runtime folder that answers.
func findWaylandSocket(name string) (string, error) {
	dir := runtimeDir()
	if name != "" {
		path := name
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, name)
		}
		if !answers(path) {
			return "", fmt.Errorf("no Wayland compositor answers at %s", path)
		}
		return path, nil
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "wayland-*"))
	best, bestTime := "", int64(0)
	for _, path := range matches {
		if strings.HasSuffix(path, ".lock") {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode()&os.ModeSocket == 0 || !answers(path) {
			continue
		}
		if t := info.ModTime().UnixNano(); best == "" || t > bestTime {
			best, bestTime = path, t
		}
	}
	if best == "" {
		return "", fmt.Errorf("no running Wayland compositor: no wayland-* socket in %s answers (log in on the desktop, or name one with --wayland-display)", dir)
	}
	return best, nil
}

func answers(path string) bool {
	conn, err := net.Dial("unix", path)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// openWayland opens a Wayland host: screen, mouse and keyboard, and the
// clipboard on the same connection (off, with a message, when the
// compositor has no data control).
func openWayland(socket, output string) (Screen, Clipboard, func(), string, error) {
	w, err := DialWayland(socket, output)
	if err != nil {
		return nil, nil, nil, "", err
	}
	clip, err := newWlClipboard(w)
	if err != nil {
		fmt.Fprintln(os.Stderr, "rustopviewer: clipboard off:", err)
		return w, nil, func() { w.Close() }, w.Describe(), nil
	}
	return w, clip, func() { w.Close() }, w.Describe() + ", clipboard through data control", nil
}
