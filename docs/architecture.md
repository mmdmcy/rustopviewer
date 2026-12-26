# Architecture

Go standard library only; the X11 host in five files, the Wayland host
in five, the Windows host in five more, the macOS host in three, and the
page:

- `x11.go`: an X11 client over the local socket. Connection setup with the
  MIT-MAGIC-COOKIE-1 from the Xauthority file, GetImage of the root window
  (ZPixmap, 32 bits per pixel), the keyboard mapping (GetKeyboardMapping),
  and XTEST FakeInput for pointer moves, buttons (4/5 = wheel) and keys.
- `clipboard.go`: the X11 clipboard on a second connection, driven by one
  goroutine. It owns the CLIPBOARD selection from an unmapped input-only
  window to offer the viewer's text (SelectionRequest answered for
  TARGETS, UTF8_STRING, TEXT and STRING, the property written in pieces
  the server accepts), and reads another program's text with
  ConvertSelection and GetProperty, INCR included. Text only, at most 1 MB
  either way; more is refused with a message.
- `rfb.go`: a VNC (RFB 3.8) client for a VNC server on loopback, as a
  screen: VNC authentication (security type 2, DES), a 32-bit BGRX pixel
  format like X11's, Raw and CopyRect updates and desktop size changes
  kept in a framebuffer, PointerEvent (buttons as a mask, 4/5 = wheel) and
  KeyEvent (X keysyms, as keys.go makes them). A capture asks for what
  changed and waits for it, at most a second. A dropped connection is
  opened again on the next call, with the same password. Anything the
  server sends that was not asked for ends the connection with its name.
- `pasteboard.go`: a clipboard through two commands; on a Mac `pbpaste`
  and `pbcopy`, with `LANG=en_US.UTF-8` (without it they speak MacRoman
  and lose what it lacks). Text only, at most 1 MB either way.
- `host_x11.go` (Linux): the X11 screen and clipboard. `host_darwin.go`
  (macOS): macOS's own Screen Sharing on `127.0.0.1:5900` through `rfb.go`,
  with the VNC password from `~/.config/rustopviewer/vnc-password` (refused
  when others can read it), and the pasteboard; `rustopviewer install`
  makes the password and waits until Screen Sharing takes it.

  Why Screen Sharing on a Mac (measured on macOS 26.6.2): an SSH session
  cannot capture the screen (`screencapture` says "could not create image
  from rect"), so a program of our own would have to run in the signed-in
  session with macOS's Screen Recording and Accessibility permissions,
  which macOS keeps per program path (a new path with every versioned
  install) and asks for again, and would need cgo or hand-written assembly
  to reach CoreGraphics. Screen Sharing is Apple's, holds those
  permissions, works at the lock screen and starts only on a connection;
  RustOp Viewer stays a cross-built Go binary that asks macOS for nothing.
- `wlwire.go` (Linux): the Wayland wire protocol over the compositor's
  Unix socket. Requests are the object id, size and opcode, and arguments
  padded to 4 bytes in the machine's byte order; file descriptors travel
  beside them (SCM_RIGHTS). One goroutine reads events and hands each to
  its object's handler; `wl_display.sync` makes a round trip; ids freed
  by `delete_id` are used again. Shared memory is a memfd (an unlinked
  file in `$XDG_RUNTIME_DIR` where the system call is unknown).
- `wayland.go` (Linux): the Wayland screen and input. The registry's
  globals are bound at the versions spoken here; every `wl_output` is
  bound to learn its name, position and mode. The screen comes through
  ext-image-copy-capture-v1 when the compositor offers it with the output
  capture source: one session for the output, one shared-memory buffer
  reused while the buffer constraints hold (damaged whole when new, after
  that the compositor copies what changed), and one frame at a time.
  Otherwise through wlr-screencopy-unstable-v1: a frame per capture, which
  names its buffer, then `copy_with_damage`. Both protocols let the
  compositor hold a capture until the output changes; `Capture` waits a
  second and then returns the last frame, leaving the capture asked for,
  so a still screen costs no copying. `RUSTOPVIEWER_WAYLAND_CAPTURE=wlr-screencopy`
  (or `ext-image-copy-capture`) chooses the protocol, to test the other
  one or to step around a compositor's fault. The mouse is a
  `zwlr_virtual_pointer_v1` made for the output (version 2), so absolute
  motion in the frame's pixels maps onto that output at any scale;
  buttons are Linux's BTN codes, the wheel is one discrete notch (value
  15) per step. The cursor is left out of the picture: the browser shows
  its own.
- `wlkeymap.go` (Linux): the `zwp_virtual_keyboard_v1` and its keymap,
  written here in XKB's text format and passed as a file: a US layout on
  Linux key codes (so shortcuts and key-code bindings see the usual
  keys), the named keys of `keys.go`, and 17 spare codes that take any
  other character, the keymap sent again when one changes meaning. A
  shifted symbol gets a Shift of its own, as on X11; the modifier state
  is sent after every change, as the protocol asks.
- `wlclipboard.go` (Linux): clipboard text through ext-data-control-v1,
  else zwlr_data_control_v1, on the same connection. The viewer's text
  becomes a data source offered as `text/plain;charset=utf-8`,
  `UTF8_STRING`, `text/plain`, `TEXT` and `STRING`, written to each
  program that asks; it goes when the compositor cancels it. The remote's
  text comes from the current offer through a pipe, at most 1 MB, five
  seconds at most.
- `wlhost.go` (Linux): finding the compositor and opening the host.
  `host_x11.go` chooses: with `--backend auto`, Wayland when
  `--wayland-display` or `$WAYLAND_DISPLAY` names a compositor, X11 when
  `--display` or `$DISPLAY` names a display, otherwise the newest
  `wayland-*` socket in `$XDG_RUNTIME_DIR` (or `/run/user/UID`) that
  accepts a connection, otherwise X display `:0`. An SSH session has
  neither variable, so it finds the compositor of the person signed in
  as the same user. The output shown is the one `--output` names, else
  the one at the layout's position 0,0, else the first announced.

  Why the compositor's own protocols and not the desktop portal: the
  portal needs D-Bus and PipeWire clients (much more code on the standard
  library) and asks the person at the screen to share it, which nobody
  answers on an unattended machine. Hyprland, sway and the other
  wlroots-style compositors offer the protocols to any program of the
  user; GNOME and KDE Plasma offer capture only through the portal.

  Tested end to end in an Arch Linux container: Hyprland 0.57.2 (running
  on its Wayland backend inside a headless mutter, as Hyprland has no
  headless backend of its own) and sway 1.12 (headless), each with both
  capture protocols. The frames match what `grim` reads from the
  compositor, `hyprctl cursorpos` and `wev` show the pointer where the
  viewer put it, text typed through the virtual keyboard reaches a
  terminal (`hi!A€é`), and `wl-copy` and `wl-paste` see the clipboard
  both ways. What that does not cover: Hyprland on real hardware (its DRM
  backend), fractional scales, rotated outputs, and Hyprland's
  permission prompts.
- `keys.go`: browser key names to X keysyms (X11 and RFB both use them).
- `tiles.go`: 64×64 dirty-tile JPEG delta encoder (`ROV1` binary frames).
  Each tile is hashed directly from the BGRX capture buffer without
  allocating; only changed tiles are copied into one reusable 64×64 RGBA
  buffer, JPEG-encoded at the active quality (`fast`/`balanced`/`crisp`),
  and streamed over `/delta`.
- `monitors.go`: shared `Monitor` descriptor, `MultiMonitor` interface,
  and pure-Go Windows virtual-desktop coordinate mapping (`0..65535`
  across negative-origin multi-monitor layouts).
- `files.go`, `dib.go`: non-destructive upload staging into `Downloads`,
  filename sanitization, `text/uri-list` / `x-special/gnome-copied-files` /
  `CF_HDROP` codecs, pure-Go PNG↔`CF_DIB` conversion, and per-session
  download tokens.
- `server.go`: HTTP. `/?k=KEY` sets the session cookie; `/`,
  `/viewer.js` and `/viewer.css` are the page; `/delta` streams
  length-prefixed `ROV1` tile frames (with `/stream` multipart JPEG kept
  as fallback); `/monitors`, `/monitor` and `/quality` switch monitors
  and stream quality live; `/input` takes a JSON batch of events;
  `/clipboard/set`, `/clipboard/get`, `/clipboard/image`,
  `/clipboard/image/get`, `/files/upload` and `/files/download` carry
  clipboard text, PNG images and files; `/info` reports screen size,
  monitors and capabilities. A capture loop runs only while someone
  watches, up to 30 fps while the screen changes and 2 fps when still.
- `main.go`: `serve`, listening on a private socket or loopback only;
  `install` and `uninstall` for what a platform needs once; `host_x11.go`
  opens the X11 or the Wayland host, `host_windows.go` the Windows one, `host_darwin.go`
  the macOS one.
- `screen_windows.go`: the primary monitor read with GDI (BitBlt into a
  bitmap, GetDIBits out of it, CAPTUREBLT for layered windows), per-monitor
  DPI awareness so a scaled display is read in real pixels, SendInput for
  the mouse (absolute coordinates over the primary monitor, the wheel in
  notches) and the keyboard.
- `winkeys.go`: how a Windows host types a key, kept apart so it is
  tested anywhere: named keys as virtual keys; a character as the key that
  types it on the focused window's layout (VkKeyScanEx), with Shift for
  the press if needed, so Ctrl+C or Win+R work; otherwise (not on the
  layout, needs AltGr, or Shift held where the layout needs none) as the
  character itself (KEYEVENTF_UNICODE). Every press gets its release.
- `clipboard_windows.go`: CF_UNICODETEXT through OpenClipboard,
  GlobalAlloc and SetClipboardData, read back with GetClipboardData;
  CRLF there, LF here; at most 1 MB of UTF-8 either way.
- `host_windows.go`, `winhost.go`: over SSH (a window station that is not
  interactive, as in session 0) `serve` writes the session's key and
  address to `%LOCALAPPDATA%\rustopviewer\session`, opened with
  FILE_FLAG_DELETE_ON_CLOSE so Windows removes it when `serve` exits, and
  runs the user's task (`schtasks /run`). The task runs a copy of this
  program marked as a GUI program (PE subsystem 2, what `-H windowsgui`
  sets, so no console window opens) as `rustopviewer host`: it reads the
  file, serves on the loopback address, writes `ready ADDR` or `error: ...`
  to `host.log` for `serve` to read, and stops when the file goes. The
  task (`schtasks /create /xml`): InteractiveToken, LeastPrivilege, no
  trigger, on battery too, no time limit, one at a time.
- `viewer.html`, `viewer.js`, `viewer.css`: the page. Ctrl+V lets the
  browser's paste event hand over its clipboard (no permission needed);
  input waits until the host owns that text, then the keys go through.
  After a copy shortcut it fetches the host's text and writes it with
  `navigator.clipboard.writeText()` when it is new. `/info` says the
  host's system; between a Mac and a computer that is not one, Control and
  Meta (⌘) change places in the keys it sends, and the paste it presses is
  ⌘V on a Mac.

## Encryption

RustOp Viewer adds no cryptography of its own: the viewer is reached only
through an SSH tunnel, so the connection's key exchange is SSH's. OpenSSH
9.0 and newer use sntrup761x25519-sha512 by default and OpenSSH 10.0 and
newer mlkem768x25519-sha256, both post-quantum hybrids; use one of them on
both ends.

## Driven by another tool

A fleet tool that opens it for you does what the README does by hand: it
asks the device for its home and viewer version (`rustopviewer version`),
opens one SSH session that forwards a free local port to the device's
socket and runs `rustopviewer serve --until-stdin-closes`, reads the
`ready key=` line, opens the browser on `/?k=KEY`, and ends the session
(and with it the viewer) when you are done. Nothing else is needed: no
account, no registry, no setting on the device.
