# Roadmap

1. **Linux X11 hosts** (done in 0.3): screen, mouse, keyboard, browser viewer.
2. **Windows hosts** (done in 0.4, multi-monitor in 0.5): capture, input
   and clipboard (text, images, files) through Windows' own DLLs, reached
   over Windows' OpenSSH server; the screen shown by a per-user Task
   Scheduler task only while a session lasts. Next: DXGI Desktop
   Duplication if GDI proves too slow on a real 4K screen.
3. **macOS hosts** (done in 0.4, images and files in 0.5): through macOS's
   own Screen Sharing, clipboard text with pbcopy/pbpaste and images/files
   on demand via osascript.
4. **Choosing a monitor and lower bandwidth** (done in 0.5): live monitor
   switching on Windows and Wayland hosts, and 64×64 dirty-tile JPEG delta
   streaming (`/delta` onto `<canvas>`, up to 30 fps) with quality presets
   (`Fast`, `Balanced`, `Crisp`), Fit/1:1 toggle, Fullscreen and MJPEG
   fallback (`/stream`).
5. **Clipboard and files** in both directions: text (up to 1 MB), PNG images
   (up to 16 MB) and files (drag-and-drop, paste, on-demand download up to
   256 MB per file) across Linux X11/Wayland, Windows and macOS hosts, with
   Control and ⌘ swapped between a Mac and a non-Mac.
6. **Phones**: sign-in through an OpenID Connect provider for viewers that
   cannot open an SSH tunnel.
7. **Wayland hosts** (done for wlroots-style compositors such as
   Hyprland and sway): screen capture, a virtual mouse and keyboard and
   data control spoken directly over the compositor's socket, one output
   at a time. Next: GNOME and KDE Plasma through the desktop portal
   (ScreenCast and RemoteDesktop), which needs a D-Bus client and
   PipeWire; and sending only the damaged areas the compositor reports.
