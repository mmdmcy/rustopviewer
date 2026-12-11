# Clipboard

Text goes both ways, up to 1 MB.

Text goes both ways, up to 1 MB:

- **Paste on the remote:** press Ctrl+V in the viewer. The browser hands
  its clipboard to the page with the keystroke; RustOp Viewer makes that
  text the remote's clipboard first and then sends the keys, so the remote
  app pastes it. **Paste here** (top right) does the same and presses
  Ctrl+V on the remote for you.
- **Copy from the remote:** copy there as usual (Ctrl+C, Ctrl+X,
  Ctrl+Shift+C in a terminal); a moment later the text is on this
  computer's clipboard. Only new text comes over, so Ctrl+C to stop a
  program in a remote terminal leaves your own clipboard alone. **Copy from
  remote** fetches it on demand.

Between a Mac and a computer that is not one, Control and ⌘ change places:
Ctrl+C, Ctrl+V and the other shortcuts of a PC keyboard do the Mac's ⌘C
and ⌘V on a Mac, ⌘C and ⌘V on a Mac viewer do Ctrl+C and Ctrl+V on Linux
and Windows, and the other key (the Windows key, or Control on the Mac) gives what is
left. **Paste here** presses ⌘V on a Mac and Ctrl+V elsewhere.

What the browser asks for: the viewer runs on `127.0.0.1`, which browsers
count as a secure context, so the clipboard API is there. Ctrl+V needs no
permission. **Paste here** reads the clipboard with
`navigator.clipboard.readText()`: Chrome and Edge ask once per address,
Firefox and Safari show a Paste button to click. Writing the remote's text
needs the page focused, and some browsers allow it only right after a key
press or click. When the browser refuses either way, the page says so and
opens a box: paste into it and press Send, or copy the remote's text from
it, already selected.

The text travels only inside same-origin JSON requests, like mouse and
keyboard input: never in a URL, and never logged. On an X11 host RustOp
Viewer owns the X11 CLIPBOARD selection while it holds your text, so it
stays pasteable until another program copies or the session ends; a
Wayland host does the same with the seat's selection; on a Windows host the text goes on Windows' clipboard (CF_UNICODETEXT, lines
ending in CRLF there and LF here) and stays there after the session; on a
Mac it is on the pasteboard like anything copied there. Images and files
do not travel yet.
