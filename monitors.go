package main

import (
	"errors"
	"fmt"
	"strings"
)

// Monitor describes one display attached to the host.
type Monitor struct {
	Name    string `json:"name"`
	X       int    `json:"x"`
	Y       int    `json:"y"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Primary bool   `json:"primary"`
	Active  bool   `json:"active"`
}

// MultiMonitor is implemented by screen backends that can list and switch
// between monitors while serving.
type MultiMonitor interface {
	Monitors() []Monitor
	SelectMonitor(name string) error
}

// findMonitor returns the index of the monitor with the exact given name,
// or an error listing the available monitor names.
func findMonitor(list []Monitor, name string) (int, error) {
	if len(list) == 0 {
		return -1, errors.New("no monitors are available")
	}
	names := make([]string, len(list))
	for i, m := range list {
		if m.Name == name {
			return i, nil
		}
		names[i] = m.Name
	}
	return -1, fmt.Errorf("no monitor named %q; available monitors: %s", name, strings.Join(names, ", "))
}

// virtualDesktopMouse maps a pixel (x, y) on mon into Windows
// MOUSEEVENTF_ABSOLUTE | MOUSEEVENTF_VIRTUALDESK coordinates (0..65535)
// across the virtual desktop (vx, vy, vw, vh). Negative vx/vy occur when
// a secondary monitor sits left of or above the primary monitor.
func virtualDesktopMouse(mon Monitor, x, y, vx, vy, vw, vh int) (dx, dy int32) {
	if vw <= 1 || vh <= 1 || mon.Width <= 0 || mon.Height <= 0 {
		return 0, 0
	}
	px := clamp(x, mon.Width) + mon.X - vx
	py := clamp(y, mon.Height) + mon.Y - vy
	return virtualAbsolute(px, vw), virtualAbsolute(py, vh)
}

func virtualAbsolute(pixel, size int) int32 {
	if size <= 1 {
		return 0
	}
	p := int64(clamp(pixel, size))
	s := int64(size)
	// Round up so Windows' integer truncation lands on that exact pixel,
	// matching absolute() in winkeys.go while avoiding 32-bit overflow.
	v := (p*65536 + s - 1) / s
	if v < 0 {
		return 0
	}
	if v > 65535 {
		return 65535
	}
	return int32(v)
}
