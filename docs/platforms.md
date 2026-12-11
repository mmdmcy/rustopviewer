# Platforms

RustOp Viewer runs on Linux, Windows and macOS. This page covers each system.

## Linux: X11 and Wayland

`serve` shows an X11 desktop or a Wayland compositor's, whichever runs:

- `$WAYLAND_DISPLAY` or `--wayland-display NAME` names a compositor:
  Wayland.
- `$DISPLAY` or `--display :N` names an X display: X11.
- Neither, as in an SSH session: the compositor whose `wayland-*` socket
  in `$XDG_RUNTIME_DIR` answers (the newest, when several do), else X
  display `:0`. When neither is there, `serve` says so and names the
  folder it searched.

`--backend wayland` or `--backend x11` decides instead. The start line
names what `serve` opened: the socket, the output and the capture
protocol.

On Wayland, RustOp Viewer speaks the compositor's own protocols, so it
works with compositors that offer them, such as Hyprland and sway
(tested with Hyprland 0.57 and sway 1.12).

| What | Protocol |
| --- | --- |
| Screen | ext-image-copy-capture-v1, else wlr-screencopy-unstable-v1 |
| Mouse | wlr-virtual-pointer-unstable-v1 |
| Keyboard | virtual-keyboard-unstable-v1, with a keymap of RustOp Viewer's own |
| Clipboard | ext-data-control-v1, else wlr-data-control-unstable-v1 |

GNOME and KDE Plasma offer screen capture and input to other programs
only through the desktop portal, which asks the person at the screen;
RustOp Viewer does not use it yet (see [ROADMAP](../ROADMAP.md)).

With several monitors, Wayland shows one output: the one at the top-left
corner of the layout (position 0,0), or the one `--output NAME` names.
The start line lists the outputs by name when there are several. On X11
the viewer shows the whole X screen, all monitors together.

On Hyprland with `ecosystem:enforce_permissions` on, Hyprland asks before
a program reads the screen; allow RustOp Viewer's path for `screencopy`
in its permission rules, or answer the prompt on the screen. With the
setting off (Hyprland's default), nothing asks.

## Windows

In PowerShell, as yourself (no administrator):

```powershell
irm https://github.com/mmdmcy/rustopviewer/releases/latest/download/install.ps1 | iex
```

It puts `rustopviewer.exe` in `%LOCALAPPDATA%\rustopviewer` after checking
it against the release's `SHA256SUMS`, adds it to your PATH, and opens this
PC's own screen in your browser as a check (`rustopviewer serve --open`;
Ctrl+C ends it).

From another computer, reach it like a Linux host, with a TCP forward
(OpenSSH for Windows forwards no Unix sockets):

```bash
ssh -L 127.0.0.1:47800:127.0.0.1:47800 pc \
  rustopviewer serve --until-stdin-closes
# it prints: ready key=KEY
# open http://127.0.0.1:47800/?k=KEY
```

A fleet tool can do the same in one step:
[driven by another tool](architecture.md#driven-by-another-tool) says
what it runs.

Windows shows the screen only to programs in your signed-in desktop
session, and an SSH session has none. So `serve` over SSH hands the screen
to a task of yours in Task Scheduler, which runs only while you are signed
in, without administrator rights and without a trigger; the first session
sets it up (`rustopviewer install` does the same, `rustopviewer uninstall`
removes it). The session's key goes to the task in a file only you can
read, which Windows deletes when `serve` ends, however it ends; the task's
side stops within a second of that. Between sessions nothing runs.

What Windows does not allow: the lock screen, UAC prompts and Ctrl+Alt+Del
are a secure desktop no program can read or type into, and a window
running as administrator takes no input from a program that is not. The
viewer shows the primary monitor, in real pixels on scaled displays.

## A Mac

On a Mac, macOS's own Screen Sharing shows the screen and takes the mouse
and keyboard; RustOp Viewer talks to it on `127.0.0.1:5900` from the SSH
session and serves the same viewer page. macOS does not let an SSH session
capture the screen itself, and a program of its own would need macOS's
Screen Recording and Accessibility permissions, asked again after updates.
Screen Sharing already holds them, works at the lock screen too, and macOS
starts it only when a connection comes. The clipboard goes through
`pbpaste` and `pbcopy`.

Once, on the Mac:

```bash
rustopviewer install
```

It makes a VNC password only RustOp Viewer knows (8 random characters in
`~/.config/rustopviewer/vnc-password`, readable by this account only), puts
it on the clipboard and opens System Settings → General → Sharing. There:
turn on Screen Sharing, click ⓘ beside it, then Computer Settings…, tick
"VNC viewers may control screen with password", paste the password and
click OK. `install` waits until Screen Sharing takes it, then clears the
clipboard. After that `rustopviewer serve` works on the Mac like anywhere
else. `rustopviewer uninstall` moves the password aside; turning Screen
Sharing off is System Settings' switch.

Screen Sharing listens on every network the Mac joins (Apple's design;
there is no setting to keep it to the Mac itself), guarded by the
account's password and this VNC password; see [SECURITY](../SECURITY.md).

## Supported

- Hosts: Linux with an X11 desktop (Cinnamon, MATE, Xfce, KDE on X11, …)
  or a wlroots-style Wayland compositor (Hyprland, sway, …), Windows 10
  and 11 (its primary monitor), and macOS 12 or newer through Screen
  Sharing. GNOME and KDE on Wayland are not supported yet (see
  [ROADMAP](../ROADMAP.md)).
- Viewers: any current browser.
