# arknights-dl

Installs or updates the official Arknights Global Windows PC game files directly from the official CDN. No launcher installer or launcher metadata is involved — when it finishes, run `Arknights.exe` from the destination directory.

Point it at an existing install to update it: files that already match the latest manifest are kept, and only new or changed files are downloaded.

## Requirements

- [Go 1.27](https://go.dev/dl/) to build from source
- Around 3.6 GiB of free disk space for a fresh install
- Network access to the official launcher API and CDN

## Install

Install directly from GitHub with Go 1.27 or newer:

```sh
go install github.com/SpectralJager/arknights-dl@latest
```

This places `arknights-dl` (or `arknights-dl.exe` on Windows) in Go's bin directory: `$(go env GOPATH)/bin` on macOS/Linux (usually `~/go/bin`) or `%USERPROFILE%\go\bin` on Windows. Make sure that directory is on your `PATH`.

Or build from a clone:

```sh
go build -o arknights-dl .
```

## Usage

```sh
arknights-dl -out /path/to/Arknights
```

On Windows:

```sh
arknights-dl.exe -out "C:\Games\Arknights"
```

| Flag | Default | Description |
| --- | --- | --- |
| `-out` | _(required)_ | Destination directory. Created if missing. |
| `-jobs` | `8` | Number of parallel downloads. |
| `-proxy` | _(none)_ | Proxy URL. Supported schemes: `http`, `https`, `socks4`, `socks4a`, `socks5`, `socks5h`. |
| `-version` | `false` | Resolve and print the latest game version and exit. |

Flags use Go's standard syntax: both `-out` and `--out` work.

Examples:

```sh
# Check the latest version without downloading
arknights-dl -version

# Fresh install or update an existing directory
arknights-dl -out /path/to/Arknights -jobs 4
```

Exit codes: `0` on success or when already up to date, `1` on download or network failure, `2` on invalid usage or proxy settings.

## Updates

Point `-out` at an existing install. Before downloading, the tool checks each file from the latest manifest against the local copy by size and CRC-64:

- **unchanged** — already correct and left alone
- **replaced** — exists but differs; the old file stays in place until its replacement downloads and verifies
- **new** — missing and downloaded

Only replaced and new files are downloaded and counted in the progress display. If nothing needs downloading:

```text
already up to date: 3172 files verified
```

Otherwise it prints a summary before starting:

```text
124 unchanged, 2 replaced, 46 new; downloading 812.4 MiB in 48 file(s)
```

Files that are no longer in the manifest are not deleted, since there is no launcher metadata to distinguish them from files you added yourself.

## Progress

When stderr is a terminal, a live [Bubble Tea](https://github.com/charmbracelet/bubbletea) view shows overall progress plus active downloads. Each active row is capped at 10, sorted by remaining bytes (largest first), and formatted as percent, downloaded/size, then path:

```text
[124/3172] 1.65 GiB / 3.61 GiB  45.7%  22.3 MiB/s  ETA 1m30s
active:
   67%  58.2 MiB/86.5 MiB  .../some_long_file_name.ab
   12%  4.1 MiB/34.0 MiB   Arknights_Data/StreamingAssets/another_file.unity3d
```

When output is piped or captured, it prints a plain-text snapshot every 10 seconds and once at the end, without ANSI escape codes. Errors are shown above the live view.

## Proxy

Pass `-proxy` with the protocol chosen from the URL scheme. Credentials are taken from the URL when present.

```sh
# HTTP proxy
arknights-dl -out ./Arknights -proxy http://127.0.0.1:8080

# HTTP proxy with authentication
arknights-dl -out ./Arknights -proxy http://user:pass@proxy.example:8080

# HTTPS proxy
arknights-dl -out ./Arknights -proxy https://user:pass@proxy.example:8443

# SOCKS5 / SOCKS5 with remote DNS
arknights-dl -out ./Arknights -proxy socks5://user:pass@127.0.0.1:1080
arknights-dl -out ./Arknights -proxy socks5h://127.0.0.1:1080

# SOCKS4 / SOCKS4a
arknights-dl -out ./Arknights -proxy socks4://127.0.0.1:1080
arknights-dl -out ./Arknights -proxy socks4a://user@127.0.0.1:1080
```

- `http`, `https`, `socks5`, and `socks5h` use Go's built-in proxy support.
- `socks4` resolves target hostnames locally; `socks4a` sends the hostname to the proxy. SOCKS4 cannot target IPv6 addresses.
- SOCKS4 has no password field: a username is sent as the user ID, and a URL containing a password is rejected.
- When `-proxy` is omitted, standard `HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY` environment variables are honored.
- An explicit `-proxy` applies to every request: version lookup, manifest fetch, and downloads.
- Invalid proxy URLs exit with code `2`; error messages do not echo the proxy URL or password.

## Resuming and failures

Downloads are written to `.part` files and moved into place only after the size and CRC-64 match the manifest. Interrupted downloads resume with HTTP Range requests when the server supports them.

Press Ctrl-C to stop, then run the same command again to resume. The tool retries failed requests a few times, alternating between the primary and backup CDN.

## How it works

1. Resolves the latest Global PC release through the official launcher API.
2. Downloads the release manifest and deduplicates repeated paths.
3. Classifies every file against the destination directory.
4. Downloads pending files from the official CDN, verifying each one before keeping it.

The tool does not write or read launcher metadata; it only writes game files and temporary `.part` files into `-out`.

## License

[MIT](LICENSE)

## Disclaimer

This is an unofficial fan tool and is not affiliated with or endorsed by Hypergryph, Studio Montagne, or YoStar. Arknights and its game files belong to their respective owners. Use at your own risk.
