# AGENTS.md

Guidance for coding agents working in **Zond** (`github.com/pparshin/zond`), a local desktop REST and unary gRPC client built with Go, Wails v3, and a zero-dependency embedded web UI.

## Setup & Prerequisites

- **Go**: version matching `go.mod` (`1.27.5`), with `CGO_ENABLED=1` on macOS/Linux (`CGO_ENABLED=0` works for Windows).
- **Platform dependencies**:
  - **macOS 13+**: Xcode Command Line Tools (`xcode-select --install`).
  - **Linux (Ubuntu 24.04+ / Debian 13+)**: `libgtk-4-dev`, `libwebkitgtk-6.0-dev`, `pkg-config` (plus `dpkg-dev` for `.deb` packaging).
  - **Windows 10/11**: Microsoft Edge WebView2 Runtime (plus optional `go-winres` for `.ico`/manifest PE resources).
- **Tooling**: `golangci-lint` v2 (CI uses `v2.1.6`) and optionally `govulncheck`.
- **Runtime env overrides** (optional for dev/debugging): `ZOND_WORKSPACES_DIR`, `ZOND_CONFIG_DIR`, `ZOND_CACHE_DIR`, `ZOND_LOG_DIR`, `ZOND_LOG_LEVEL`.

## Build, Test & Lint Commands

```bash
# Format, lint, and run race tests (recommended before finishing changes)
make check

# Individual targets
make build            # Build ./bin/zond (auto-sets macOS min version 13.0)
make build-release    # Stripped -trimpath CGO release build
make build-windows    # Cross-compile ./bin/zond.exe (CGO_ENABLED=0, -H=windowsgui)
make test             # go test -race -count=1 ./...
make lint             # golangci-lint run ./...
make fmt              # gofmt -s -w .
make clean            # Remove bin/ and dist/

# Targeted test run
go test -race -count=1 ./internal/<pkg> -run TestName

# Vulnerability check (runs in CI)
govulncheck ./...

# Packaging
./packaging/macos/build_app.sh      # Set UNIVERSAL=1 for arm64+amd64
./packaging/linux/build_deb.sh
./packaging/linux/build_tarball.sh
./packaging/windows/build_zip.sh    # Or .\packaging\windows\build_zip.ps1 on Windows
```

## Architecture & Package Boundaries

- `cmd/zond` — Thin entrypoint (`main` -> `run`): signal handling, config/logger setup, dependency wiring.
- `internal/desktop` — Wails v3 shell, CSP middleware, native menus/dialogs, `Bridge` RPC methods, and embedded `ui/` assets. **Keep all Wails imports strictly inside `internal/desktop`.**
- `internal/app` — Headless `Service` coordinator (workspace lifecycle, sync, execution, polling).
- `internal/domain` — Versioned JSON models (`SchemaVersion = 1`) and execution DTOs.
- `internal/storage` — Atomic file writes, ID validation, cross-platform workspace locking (`flock` on Unix, `LockFileEx` on Windows), drafts/cache.
- `internal/runner` — HTTP and unary gRPC (`dynamicpb`/`protojson`) execution engine.
- `internal/netguard` — Target parsing, connect-time IP checks, trusted recipients, TLS profiles, proxy & client pooling.
- `internal/importer` — Local `.proto` (`protocompile` + embedded `googleapis`), gRPC reflection (`v1`/`v1alpha`), OpenAPI/Swagger (`kin-openapi`), smart sync/merge.
- `internal/auth` — Manual Bearer and auto-login with RFC 6901 JSON Pointer extraction and `singleflight`.
- `internal/secrets` — `Store` interface, OS keyring (`go-keyring`) with in-memory fallback, and `MemoryStore` for tests.
- `internal/template` — Single-pass `{{var}}` interpolation with sticky secret propagation.
- `internal/transfer` — Whitelist-only portable JSON export/import.
- `internal/config` — Platform paths, settings validation, rotating JSON `slog` logger.

## Coding Rules

### Go Conventions
- Keep code compliant with `.golangci.yml`: `gofmt` + `goimports` (stdlib, third-party, then `github.com/zond-app/zond/...`), and all enabled linters (`bodyclose`, `copyloopvar`, `errcheck` including type assertions, `errorlint`, `gocritic`, `govet` with `nilness`, `ineffassign`, `misspell`, `nilerr`, `revive`, `staticcheck`, `unconvert`, `unused`).
- Wrap errors with `%w` and check them with `errors.Is` / `errors.As`.
- Use explicit constructor injection and functional options (e.g., `app.NewService(..., app.WithSecretStore(...))`); avoid mutable global state.
- Persist files via `storage.WriteJSONAtomic` / `storage.WriteBytesAtomic` (`0600` files, `0700` dirs) and validate filename-derived IDs with `storage.ValidateID`.

### Frontend (`internal/desktop/ui`)
- Zero runtime dependencies: plain ES modules, HTML, and CSS only (no npm, bundlers, or external assets).
- Build DOM with `el()` / standard DOM APIs and `textContent` only—never use `innerHTML` or parse untrusted API responses as HTML.
- Preserve the strict CSP in `securityHeadersMiddleware` (`internal/desktop/desktop.go`).
- Keep UI labels, toasts, dialogs, and native menu strings localized in both English and Russian (`internal/desktop/ui/i18n.js` and `internal/desktop/i18n.go`), defaulting to the system language with English fallback.
- Expose only scoped user actions on `desktop.Bridge`; never pass raw absolute filesystem paths or secret values to the WebView (use opaque binding IDs or ephemeral tokens such as `FileSelection`, `DirSelection`, `ImportPickResult`).

### Security Invariants
- **Secrets**: Store only via `secrets.Store`. Never write secret values to workspace JSON, portable exports, drafts, response caches, or logs (and never log request/response bodies, tokens, or auth headers).
- **Network policy**: Always parse targets via `netguard.ParseHTTPTarget` / `ParseGRPCTarget` and enforce connect-time IP checks (blocking `169.254.0.0/16`, `fe80::/10`, `fd00:ec2::254`, unspecified) and trusted-recipient checks. Never auto-follow HTTP redirects or auto-downgrade TLS.
- **Filesystem containment**: Read untrusted local `.proto` files and OpenAPI `$ref` targets through `os.Root` to block path traversal and symlink escapes.
- **Portable transfer**: Maintain whitelist sanitization in `internal/transfer`—never export secrets, local file bindings, TLS cert paths/insecure flags, proxy configs, or trusted recipients, and never trigger network calls during import.

### Testing
- Write black-box tests (`package <pkg>_test`) using `t.TempDir()`, `httptest.NewServer`, in-process gRPC servers, and `secrets.NewMemoryStore()`—never touch the real OS keyring or user home directories.
- Clean up services/servers (`defer svc.Shutdown()`, `defer srv.Close()`) and ensure `make check` passes cleanly under `-race -count=1`.
