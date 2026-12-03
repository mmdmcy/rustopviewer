# Security

RustOp Viewer controls a desktop, so it is built to be reachable only by
you:

- It never listens on a network interface: a Unix socket (directory 0700,
  socket 0600) or a loopback address; any other address is refused.
- Access goes through SSH, so SSH's keys and host keys are the
  authentication; the viewer adds a random 256-bit key per session.
- RustOp Viewer adds no encryption of its own: the tunnel's key exchange
  is SSH's. Use OpenSSH 9.0 or newer on the computer you connect from
  (sntrup761x25519-sha512, post-quantum by default), or 10.0 or newer
  (mlkem768x25519-sha256 by default), with a server that offers the same.
- The key becomes an HttpOnly, SameSite=Strict cookie. Requests must name a
  loopback host (no DNS rebinding); browsers' cross-site requests and
  foreign origins are refused; input must be JSON (no form posts); pages
  forbid framing and load only their own scripts.
- With `--until-stdin-closes` it stops when the SSH session ends.
- On Windows it listens on `127.0.0.1` only. Over SSH, `serve` hands the
  screen to the user's own Task Scheduler task (interactive token: it runs
  only in that user's signed-in session, without administrator rights, no
  trigger, no stored password). The session key reaches the task in a file
  under `%LOCALAPPDATA%\rustopviewer`, which only the user and the PC's
  administrators can open; Windows deletes it when `serve` exits, and the
  task's side stops within a second. The task's log never holds the key.
- On Wayland it talks only to the compositor's socket in the user's own
  runtime folder (`$XDG_RUNTIME_DIR`, which only that user can open), as
  any program of that user can. Its virtual mouse and keyboard exist only
  while `serve` runs. On Hyprland with permissions enforced, screen
  capture needs a rule or an answer on the screen; see the README.
- Clipboard text travels only in same-origin JSON POSTs, never in a URL;
  it is text only, at most 1 MB, and never logged. An X11 or Wayland host keeps
  the viewer's text only while it owns the clipboard; Windows and macOS keep
  it on their clipboard like anything copied there.

On a Mac, RustOp Viewer reaches the screen through macOS's own Screen
Sharing on `127.0.0.1:5900`, and only there (any other address is
refused):

- Screen Sharing itself listens on every network the Mac joins, as Apple
  made it; there is no setting to keep it to the Mac. It asks for an
  account's password, or the VNC password. Turn it off in System Settings
  when you stop using RustOp Viewer.
- The VNC password is 8 random characters (about 47 bits; VNC passwords end
  at 8) made by `rustopviewer install`, in
  `~/.config/rustopviewer/vnc-password`, readable by this account only;
  `serve` refuses the file when others can read it. Any program running as
  this account can read it, as it can use RustOp Viewer, so on that Mac
  your account's programs can see and drive the screen without macOS's
  Screen Recording prompt. VNC authentication is DES challenge-response:
  RustOp Viewer uses it only over loopback, never across a network.
- The password is never printed: `install` puts it on the clipboard for
  System Settings and clears it there once Screen Sharing takes it.

Version 0.2 and earlier (Rust) used a shared bearer token across devices;
if you ran it, stop its services and rotate that token.

Report a vulnerability through a private security advisory on GitHub.
