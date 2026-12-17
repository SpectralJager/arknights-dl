# AGENTS.md

## Project

`arknights-dl` is a Go 1.27 CLI that installs or updates the official Arknights Global Windows PC game files from the official CDN. Everything lives in two files:

- `main.go` — CLI, release resolution, manifest handling, downloader, update preflight, proxy support, Bubble Tea progress UI.
- `main_test.go` — unit and integration tests using local `httptest` servers and fake proxies.

## Commands

Run from the repository root:

```sh
gofmt -l .
go vet ./...
go test -race -count=1 ./...
go build -o /tmp/arknights-dl-bin .
```

Keep build artifacts out of the repository directory.

## Behavior to preserve

- Source game files from the official launcher API and CDN, never the launcher installer.
- Never write or read launcher metadata. The user runs `Arknights.exe` directly.
- Verify files by size and CRC-64/XZ (`crc64.ECMA`). Deduplicate normalized manifest paths; fail on conflicting duplicates. Create zero-byte entries locally.
- Update mode is automatic when `-out` points at an existing install. Unchanged files are skipped; replaced files stay in place until the `.part` file verifies and is renamed over them. Obsolete files are never deleted.
- Downloads use `.part` files, HTTP Range resume, retry/backoff with primary/backup CDN alternation, safe path validation, and Ctrl-C cancellation.
- Progress on a TTY uses Bubble Tea on stderr: one total line plus at most 10 active rows sorted by remaining bytes descending, formatted percent -> downloaded/size -> path. Piped output prints plain snapshots every 10 seconds.
- Proxy schemes: `http`, `https`, `socks4`, `socks4a`, `socks5`, `socks5h`. `http`/`https`/`socks5`/`socks5h` use `http.ProxyURL`; SOCKS4/4a use `socks4Dialer`. Empty `-proxy` keeps `http.ProxyFromEnvironment`.
- Never echo the raw proxy URL or password in errors. SOCKS4 rejects passwords (no password field in the protocol) and IPv6 targets.

## Testing notes

- Tests must not depend on the real network; use local servers and proxies.
- A live version lookup can be checked with `arknights-dl -version` (about 3.6 GiB is only downloaded on a real install/update run).
- `README.md` is user-facing documentation; update it when flags or behavior change.

## Scope

Do not add launcher metadata handling, obsolete-file deletion, or extra flags without being asked. Prefer the smallest change that fixes the issue.
