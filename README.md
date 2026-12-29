<p align="center">
    <picture>
      <source media="(prefers-reduced-motion: no-preference)" type="image/webp" srcset="docs/mobius.webp">
      <img src="docs/mobius.png" alt="Mobius" width="600">
    </picture>
</p>

# Mobius

Mobius is a [Hotline](https://en.wikipedia.org/wiki/Hotline_Communications) server for macOS, Linux, and Windows. Hotline is the late-90s chat, news, and file-sharing network that still has active servers today. Mobius aims to make running a server simple, with full compatibility for all popular Hotline clients.

## Quick start

Run a server with the sample configuration in Docker:

```bash
docker run --rm -t -p 5500:5500 -p 5501:5501 ghcr.io/jhalter/mobius-hotline-server:latest
```

Then connect a Hotline client to `localhost:5500`, either as a guest or as `admin` with the password `admin`. Changes are lost when the container stops; see Docker under [Install](#install) to keep them.

> [!IMPORTANT]
> Change the `admin` password before you open the server to anyone else. The server logs a warning at startup while the default password is still set.

## Features

- Public chat, private chat rooms, private messages, and broadcasts
- File library with browsing, uploads, downloads and [recursive filename search](docs/file-search.md) for compatible clients
- [Large file uploads and downloads](https://github.com/fogWraith/Hotline/blob/8c46c7ae48b802a79366255b19fecd63dcfe6ea5/Docs/Protocol/Capabilities-Large-File.md) for clients that negotiate them at login. Files of 4 GiB or more are hidden from classic clients. The server accepts flattened and raw uploads. Resuming a negotiated file upload requires a matching digest of the partial data fork.
- Download queueing and per-IP session limits
- Threaded news and the classic message board, with [RSS and Atom feeds imported into news](docs/feed-backed-news.md)
- [User accounts](docs/administration.md) with per-account permissions and file libraries, managed from a Hotline client
- Tracker registration and Bonjour announcement on the local network
- Static or randomly rotating [server banners](docs/banners.md)
- [TLS](docs/tls.md) on separate ports alongside the standard ports
- [Mac Roman file name translation](docs/text-encoding.md) for classic clients, and optional resource fork preservation
- File library on local disk or in [Cloudflare R2](docs/r2-file-store.md)
- Optional [HTTP API](docs/http-api.md) for bans, online users, reloads, and statistics

## Clients

Mobius works with Hotline clients from the classic Mac era through current ones, including the 1.2.3 and 1.8 series. For a terminal client that runs anywhere, see [Mobius Hotline Client](https://github.com/jhalter/mobius-hotline-client).

## Install

Mobius is a single binary.

**Homebrew (macOS and Linux)**

```bash
brew install jhalter/mobius-hotline-server/mobius-hotline-server
brew services start mobius-hotline-server
```

Homebrew builds the binary from source, which on macOS avoids Gatekeeper warnings for downloaded binaries. The configuration directory is created at `$HOMEBREW_PREFIX/var/mobius/config`, and the service logs to `$HOMEBREW_PREFIX/var/log/mobius-hotline-server.log`.

**Prebuilt binaries**

Download an archive for Linux, macOS, or Windows (amd64, arm64, or arm) from the [releases page](https://github.com/jhalter/mobius/releases).

**From source** (requires Go 1.27+)

```bash
git clone https://github.com/jhalter/mobius.git
cd mobius
make server
```

**Docker**

To keep configuration changes and serve your own files, mount a host directory as the configuration directory. Start with `-init` so an empty directory is filled with the default configuration:

```bash
export HLFILES=/home/myuser/hotline-files
mkdir -p "$HLFILES"

docker run --pull=always --rm -t \
    -p 5500:5500 -p 5501:5501 \
    --user "$(id -u):$(id -g)" \
    -v "$HLFILES":/usr/local/var/mobius/config \
    ghcr.io/jhalter/mobius-hotline-server:latest \
    -init
```

`--user` runs the server as your host user rather than root, which is safer and lets you edit the configuration files from the host. The repository also includes a [`docker-compose.yml`](docker-compose.yml).

## Configuration

Mobius keeps its configuration and data in one directory. A downloaded or source-built binary needs one created first:

```bash
mobius-hotline-server -init -config ./config
```

| Path | Purpose | Edit it? |
|------|---------|----------|
| `config.yaml` | Server name, description, trackers, limits, and other settings | Yes |
| `Agreement.txt` | Agreement shown to users when they connect | Yes |
| `banner.gif` | Server banner, 468 × 60 pixels ([details](docs/banners.md)) | Replace it |
| `Files/` | The file library users browse | Yes |
| `Users/` | One YAML file per account | Use a Hotline client |
| `MessageBoard.txt` | Message board posts | Use a Hotline client |
| `ThreadedNews.yaml` | Threaded news categories and articles | Use a Hotline client |

Every setting in [`config.yaml`](cmd/mobius-hotline-server/mobius/config/config.yaml) is described by a comment in the file. The ones most servers change:

| Setting | Description |
|---------|-------------|
| `Name`, `Description` | How the server appears on trackers |
| `EnableTrackerRegistration`, `Trackers` | List the server on public trackers |
| `MaxDownloads`, `MaxDownloadsPerClient`, `MaxConnectionsPerIP` | Download queueing and connection limits |
| `MaxTransactionsPerMinute` | Requests a client may send in a minute before it is banned for flooding (default 120) |
| `Encoding` | `macintosh` for classic clients (default), or `utf8` |
| `EnableFileSearch`, `FileSearchIndexRefreshInterval` | [File search](docs/file-search.md) is on by default for disk and R2. Periodic refreshes are off. Restart after changing either setting. |
| `EnableBonjour` | Announce the server on the local network |

Use `SIGHUP` or `POST /api/v1/reload` to update [live settings](docs/administration.md#applying-changes) without disconnecting clients.

## Running the server

By default `mobius-hotline-server` listens on ports 5500 and 5501 on all interfaces and logs to stdout. For users outside your network to connect, open or forward both ports in your firewall and router, and ports 5600 and 5601 too if you enable TLS.

| Flag | Default | Description |
|------|---------|-------------|
| `-config` | See below | Configuration directory |
| `-init` | | Fill the configuration directory with the default configuration, if it has none |
| `-bind` | `5500` | Hotline port. File transfers use the next port up. |
| `-interface` | all | IP address to listen on |
| `-log-level` | `info` | `debug`, `info`, or `error` ([logging](docs/logging.md)) |
| `-log-file` | | Also write logs to this rotating file |
| `-tls-cert`, `-tls-key` | | Certificate and key files to enable [TLS](docs/tls.md) |
| `-tls-port` | `5600` | TLS port. TLS file transfers use the next port up. |
| `-file-store` | `os` | File library storage: `os`, `memory`, or [`r2`](docs/r2-file-store.md) |
| `-api-addr` | | Address and port for the [HTTP API](docs/http-api.md) |
| `-api-key` | | Key required by the HTTP API |
| `-version` | | Print the version and exit |

Without `-config`, Mobius uses the first of `./config`, `/usr/local/var/mobius/config`, and `/opt/homebrew/var/mobius/config` that exists. Run `mobius-hotline-server -h` for every option, including backend settings covered in the guides.

To run Mobius as a systemd service, start from the sample unit file [`mobius-hotline-server.service`](cmd/mobius-hotline-server/mobius-hotline-server.service).

## Guides

- [Server administration](docs/administration.md): accounts, per-account file libraries, Drop Boxes, and reloading changes
- [TLS](docs/tls.md): certificates, ports, and client support
- [Server banners](docs/banners.md): banner formats and per-session random banners
- [Feed-backed threaded news](docs/feed-backed-news.md): import RSS and Atom feeds into news categories
- [Text encoding](docs/text-encoding.md): Mac Roman and UTF-8 file names
- [Cloudflare R2 file store](docs/r2-file-store.md): serve the file library from object storage
- [Logging](docs/logging.md): output formats and connection diagnostics
- [HTTP API](docs/http-api.md): administration endpoints and the optional Redis backend
- [Hotline protocol](https://github.com/jhalter/hotline/blob/master/docs/PROTOCOL.md): the Hotline 1.9 protocol reference, kept with the hotline library

## Go library

Mobius is built on [hotline](https://github.com/jhalter/hotline), a separate library that implements the Hotline protocol and a client you can build your own tools on:

```bash
go get github.com/jhalter/hotline
```

[Mobius Hotline Client](https://github.com/jhalter/mobius-hotline-client) is a complete client built on it.

## Development

```bash
make server   # build ./mobius-hotline-server
make test     # run tests with the race detector
make lint     # run golangci-lint
make cover    # open an HTML coverage report
```

## License

Mobius is released under the [MIT License](LICENSE.txt).
