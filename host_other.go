//go:build windows || darwin

package main

// openHostFor opens this platform's one kind of host.
func openHostFor(o serveOptions) (Screen, Clipboard, func(), string, error) {
	screen, clip, closeHost, err := openHost(o.display)
	return screen, clip, closeHost, hostName(o.display), err
}
