//go:build !linux && !windows && !darwin

package main

import "errors"

var errNoWayland = errors.New("this build has no Wayland host; it is Linux only")

func findWaylandSocket(string) (string, error) { return "", errNoWayland }

func openWayland(string, string) (Screen, Clipboard, func(), string, error) {
	return nil, nil, nil, "", errNoWayland
}
