# RustOp Viewer

Shows a device's desktop in a browser over SSH, and carries mouse, keyboard, clipboard (text and PNG images) and files both ways. Linux (X11 and Wayland), Windows and macOS hosts; the viewer is any current browser.

It does not listen on the network: it serves on a Unix socket that only its user can open, or on a loopback address. It runs only while the SSH session is open.


## Layout

- `*.go`: The `rustopviewer` program: the server, the key and session handling, and the platform hosts (`host_x11.go`, `wayland.go`, `winhost.go`, `host_darwin.go`).
- `viewer.html`, `viewer.js`, `viewer.css`: The browser viewer.
- `install.ps1`: Windows installer for the release.
- `docs/`: [Platforms](docs/platforms.md), [clipboard](docs/clipboard.md), [architecture](docs/architecture.md).
- `ROADMAP.md`, `SECURITY.md`, `CHANGELOG.md`, `CONTRIBUTING.md`: Plans, security notes, changes, contribution rules.


## Status

| Check                                 | Linux | macOS | Windows |
|---------------------------------------|-------|-------|---------|
| `go vet ./...`                        | Y     | N     | N       |
| `go test ./...`                       | Y     | N     | N       |
| `go build` (cross-compiled)           | Y     | Y     | Y       |
| `rustopviewer --help`                 | Y     | N     | N       |
| A session in a browser, on each host  | N     | N     | N       |

N: not run there. The cross-compiled builds are not run.


## Use

Serve the desktop on the device, and tunnel to it from another computer:

```sh
ssh -L 127.0.0.1:47800:/home/NAME/.local/state/rustopviewer/rov.sock server \
  rustopviewer serve --until-stdin-closes
```

`serve` prints `ready key=KEY`. Open `http://127.0.0.1:47800/?k=KEY` in the browser. The key is new for each session.

Each host has its own setup (X11 or Wayland on Linux, a task in Windows, Screen Sharing on macOS): see [docs/platforms.md](docs/platforms.md). Paste and copy: [docs/clipboard.md](docs/clipboard.md). The design: [docs/architecture.md](docs/architecture.md). A tool that drives it for you: [docs/architecture.md#driven-by-another-tool](docs/architecture.md#driven-by-another-tool).


## Build

Go 1.24 or newer, no third-party modules:

```sh
go build -trimpath -ldflags='-s -w' .
GOOS=windows go build -trimpath -ldflags='-s -w' -o rustopviewer-windows-x86_64.exe .
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags='-s -w' .
go test ./...
```

Versions up to 0.2 were a Rust program; they are at the git tag `rust-era`.


## License

MIT or Apache-2.0. See [LICENSE-MIT](LICENSE-MIT) and [LICENSE-APACHE](LICENSE-APACHE).
