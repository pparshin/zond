# Security Policy

## Threat Model

Zond is a strictly local desktop application with no cloud account, no backend server, and no telemetry.
The primary threat model assumes:

1. Users may open **untrusted** collections, `.proto` files, or OpenAPI/Swagger documents from external sources.
2. Remote API servers may return malicious or oversized responses (HTML/JS payloads, 302 redirects to attacker hosts, DNS rebinding).

## Built-in Protections

- **WebView isolation**: Strictly embedded UI assets, no external navigation/frames/scripts, strict CSP, and text-only rendering (`textContent`) for API responses.
- **Secret isolation**: Secret values live in macOS Keychain / Linux Secret Service (`go-keyring`) and are never persisted in workspace JSON, portable exports, drafts, response caches, or logs.
- **Trusted recipients & IP verification**: Secrets and tokens are sent only to explicitly approved `host:port` recipients per environment. Actual dialed IPs are validated at connect time (`net.Dialer.Control` and custom gRPC dialer) against link-local/cloud metadata ranges (`169.254.0.0/16`, `fe80::/10`, `fd00:ec2::254`) and DNS rebinding.
- **Filesystem containment**: Local `.proto` imports and OpenAPI `$ref` files are read through `os.Root` so path traversal and symlink escapes are rejected.
- **No automatic redirects & no auto-TLS downgrade**: HTTP redirects are displayed with a manual action button; insecure TLS overrides are never exported or imported.

## Reporting a Vulnerability

Please report security vulnerabilities privately via GitHub Security Advisories or by contacting the maintainers directly. Do **not** open public issues with exploit details.

When reporting, please include:
- Zond version and OS (macOS / Linux distribution)
- Steps to reproduce
- Relevant excerpt from the Zond log (`Справка → Открыть журнал`) with any private hostnames redacted if desired.
