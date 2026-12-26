# Clipboard and files

Text (up to 1 MB), PNG images (up to 16 MB) and files (up to 256 MB per file) travel in both directions over the SSH tunnel.

## Text and images

- **Paste on the remote:** press Ctrl+V (or ⌘V on a Mac) in the viewer. The browser hands its text or screenshot image to the page with the keystroke; RustOp Viewer puts it on the remote clipboard first and then sends the paste shortcut. **Paste here** (top right) does the same on demand.
- **Copy from the remote:** copy text or an image there as usual (Ctrl+C, Ctrl+X, screenshot shortcut); a moment later it is copied to this computer's clipboard. Only new content comes over, so Ctrl+C to stop a program in a remote terminal leaves your own clipboard alone. **Copy from remote** fetches it on demand.

Between a Mac and a computer that is not one, Control and ⌘ change places: Ctrl+C and Ctrl+V on a PC do ⌘C and ⌘V on a Mac, and ⌘C and ⌘V on a Mac viewer do Ctrl+C and Ctrl+V on Linux and Windows. **Paste here** presses ⌘V on a Mac and Ctrl+V elsewhere.

## Files

- **Viewer to remote:** drag and drop files onto the viewer window, click **Send file**, or copy a file in Finder/Explorer and press ⌘V / Ctrl+V in the viewer. Files stream directly into the remote account's `Downloads` folder without overwriting existing files (`name (1).ext` on collision). When the host clipboard supports files, RustOp Viewer also places the saved paths on the remote clipboard (`text/uri-list` and `x-special/gnome-copied-files` on Linux X11/Wayland, `CF_HDROP` on Windows, file URLs on macOS) so pasting into a remote app works immediately.
- **Remote to viewer:** copy one or more files on the remote (or click **Copy from remote**). RustOp Viewer reads the host clipboard's file paths on demand (never polling in the background) and shows a download bar in the top right with a one-click download link for each regular file.

## Browser permissions and security

The viewer runs on `127.0.0.1`, which browsers treat as a secure context. Ctrl+V / ⌘V needs no permission. **Paste here** reads via `navigator.clipboard.read()` / `readText()`, and writing remote text or images uses `navigator.clipboard.write()` / `writeText()`. When a browser refuses clipboard access, the viewer opens a fallback panel to paste text, copy text, or preview and download a remote PNG image.

Clipboard text, images and files travel only over authenticated, same-origin requests inside the SSH tunnel — never in a URL and never logged. File downloads serve only regular files explicitly registered from the host clipboard during the current session, keyed by random per-session tokens.
