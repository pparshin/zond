<p align="center">
  <img src="packaging/zond.svg" alt="Zond Logo" width="96" height="96" />
</p>

<h1 align="center">Zond</h1>

<p align="center">
  <strong>Local-first desktop client for REST and unary gRPC APIs.</strong><br />
  Built with Go, <a href="https://wails.io/">Wails v3</a>, and a zero-dependency web UI — no cloud accounts, no telemetry.
</p>

<p align="center">
  <strong>English</strong> · <a href="docs/readme/readme_ru.md">Русский</a>
</p>

<p align="center">
  <a href="#overview">Overview</a> ·
  <a href="#features">Features</a> ·
  <a href="#installation">Installation</a> ·
  <a href="#keyboard-shortcuts">Shortcuts</a> ·
  <a href="#data-and-paths">Data &amp; Paths</a> ·
  <a href="#security">Security</a> ·
  <a href="#license">License</a>
</p>

---

## Overview

**Zond** is a compact, local-first desktop application for exploring, testing, and debugging **REST** and **unary gRPC** services.

Your workspaces, collections, and environments are stored directly on disk as plain, versioned JSON files—easy to version and share through Git—while secrets stay strictly inside your OS keyring and never touch the filesystem or exports.

Zond is built for day-to-day API development where contracts change often, environments need strict security boundaries, and you want a fast native desktop tool without sign-in walls, cloud sync, or third-party runtime bloat.

## Features

- **REST & unary gRPC in one workspace**
  - Send HTTP requests (`JSON`, `form-urlencoded`, `multipart/form-data`, raw, binary) and unary gRPC calls powered by `dynamicpb` and `protojson` (supporting `int64`, `bytes`, `enum`, `Timestamp`, `Any`, initial metadata, trailers, and `google.rpc.Status` details).
- **Contract import & smart sync**
  - Import local `.proto` files or directories (with custom import roots and built-in `google/api` and `google/rpc`), gRPC Server Reflection (`v1` with `v1alpha` fallback, TLS, and metadata), and Swagger 2.0 / OpenAPI 3.0 & 3.1 (JSON or YAML, from file or URL with `ETag` / `If-Modified-Since`).
  - Smart merging preserves all user-defined request variants, flags affected variants as *needs review* (with a **Send anyway** option), and archives removed operations so you can rebind them later.
- **Environments, auth & OS keyring secrets**
  - Manage per-workspace environments (`dev`, `stage`, `qa`, etc.) with single-pass `{{var}}` interpolation.
  - Store secrets in **macOS Keychain**, **Linux Secret Service**, or **Windows Credential Manager** (`go-keyring`) with in-memory session fallback—never written to workspace JSON, exports, drafts, caches, or logs.
  - Built-in manual Bearer auth and automatic HTTP login with RFC 6901 JSON Pointer extraction and `singleflight` deduplication.
- **Strict network & TLS controls**
  - Trusted secret recipients per environment with connect-time IP verification (blocking cloud metadata / link-local ranges and DNS rebinding).
  - Flexible TLS profiles: system CA, custom PEM CA, mTLS, loopback plaintext, and explicit insecure mode with a warning.
  - HTTP(S) proxy support (including gRPC `CONNECT` tunneling), no automatic HTTP redirects, and no automatic TLS downgrade.
- **Git-friendly workspaces & safe portable export**
  - Workspaces live in `~/.zond` by default (or any folder you choose) using versioned JSON without secrets or machine-specific paths.
  - Portable JSON export bundles sanitized descriptors (`FileDescriptorSet`) and never includes secrets, local file bindings, proxies, trusted hosts, or insecure TLS overrides.
- **Lightweight native UX**
  - Native Go + Wails v3 shell with a zero-dependency embedded UI, light/dark/system themes, command palette, and English & Russian localization.

## Installation

Zond supports **macOS 13+**, **Linux** (Ubuntu 24.04+ / Debian 13+ or equivalent with GTK4 and WebKitGTK 6.0), and **Windows 10/11** (with Microsoft Edge WebView2 Runtime).

### Download a Prebuilt Release

Download the latest build for your platform from [GitHub Releases](https://github.com/pparshin/zond/releases):

#### macOS (13+, Universal `arm64` / `amd64`)

**Option A — Homebrew:**

```bash
brew install --cask pparshin/tap/zond
```

**Option B — `.dmg` installer (recommended for manual download):**

1. Download `Zond-<version>-darwin.dmg` and open it.
2. Drag `Zond.app` into `Applications`.

*(A `Zond-<version>-darwin.zip` archive is also attached to every release.)*

> **Note (ad-hoc signed builds without a Developer ID certificate):** on first launch, macOS Gatekeeper may block an unsigned download. Open **System Settings → Privacy & Security** and allow `Zond.app`, or clear the quarantine attribute:
>
> ```bash
> xattr -dr com.apple.quarantine /Applications/Zond.app
> ```

#### Linux — Debian / Ubuntu (`.deb`)

```bash
sudo apt install ./zond_<version>_amd64.deb
```

#### Linux — Tarball (`.tar.gz`)

Make sure `libgtk-4-1` and `libwebkitgtk-6.0-4` are installed on your system, then unpack and run:

```bash
tar -xzf zond-<version>-linux-amd64.tar.gz
cd zond-<version>-linux-amd64
./zond
```

#### Windows (10/11, `amd64`)

1. Download `zond-<version>-windows-amd64.zip` and extract it.
2. Run `zond.exe` (requires [Microsoft Edge WebView2 Runtime](https://developer.microsoft.com/en-us/microsoft-edge/webview2/), preinstalled on Windows 11 and updated Windows 10).

### Build from Source

#### Prerequisites

- **Go 1.27+** (matching `go.mod`; `CGO_ENABLED=1` on macOS/Linux, `CGO_ENABLED=0` on Windows)
- **macOS 13+**: Xcode Command Line Tools (`xcode-select --install`)
- **Linux (Ubuntu 24.04+ / Debian 13+)**:
  ```bash
  sudo apt update && sudo apt install -y libgtk-4-dev libwebkitgtk-6.0-dev pkg-config
  ```
  *(Install `dpkg-dev` as well if you plan to build `.deb` packages.)*
- **Windows 10/11**: Microsoft Edge WebView2 Runtime (optionally `go-winres` to embed the `.ico` icon and version metadata into `zond.exe`)

#### Build and Run

```bash
git clone https://github.com/pparshin/zond.git
cd zond

# Development build
make build

# Stripped release build (-trimpath)
make build-release

# Run
./bin/zond
```

#### Packaging

```bash
# macOS Zond.app + .zip + .dmg (set UNIVERSAL=1 for arm64 + amd64)
./packaging/macos/build_app.sh

# Linux .deb and .tar.gz
./packaging/linux/build_deb.sh
./packaging/linux/build_tarball.sh

# Windows portable .zip (cross-compilable from macOS/Linux, or run build_zip.ps1 on Windows)
./packaging/windows/build_zip.sh
```

#### Tests & Linting

```bash
make test   # Run tests with -race -count=1
make lint   # Run golangci-lint
make check  # Format, lint, and test
```

## Keyboard Shortcuts

| Action | macOS | Linux / Windows |
| --- | --- | --- |
| Send request | `⌘ + Enter` | `Ctrl + Enter` |
| Save request or variant | `⌘ + S` | `Ctrl + S` |
| Open command palette | `⌘ + K` | `Ctrl + K` |
| Search in response | `⌘ + F` | `Ctrl + F` |
| Toggle sidebar | `⌘ + B` | `Ctrl + B` |
| Toggle response pane | `⌘ + J` | `Ctrl + J` |
| Open settings | `⌘ + ,` | `Ctrl + ,` |

## Data and Paths

- **Default workspaces**: `~/.zond` (override with `ZOND_WORKSPACES_DIR` or pick any folder when creating a workspace).
- **Logs**:
  - macOS: `~/Library/Logs/Zond/zond.log`
  - Linux: `~/.local/state/zond/zond.log`
  - Windows: `%LocalAppData%\zond\logs\zond.log`
  - Size-rotated; override with `ZOND_LOG_DIR` or open via **Help → Open Log Folder**.
- **Settings & local bindings**: `zond` directory inside `os.UserConfigDir()` (override with `ZOND_CONFIG_DIR`).
- **Drafts, reflection cache & last responses**: `zond` directory inside `os.UserCacheDir()` (override with `ZOND_CACHE_DIR`).

## Security

Security is a core design constraint in Zond—covering WebView isolation, OS keyring secret storage, trusted-recipient enforcement, connect-time IP checks, and `os.Root` filesystem containment for untrusted contracts. See [SECURITY.md](SECURITY.md) for the full threat model and vulnerability reporting instructions.

## License

MIT — see [LICENSE](LICENSE), including the third-party dependency license summary.
