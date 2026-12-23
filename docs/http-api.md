# HTTP API

Mobius includes an optional HTTP API for server administration and user management. The complete
reference is the [OpenAPI specification](../api.yaml).

## Enabling the API

Start the server with `-api-addr` set to an address and port:

```bash
mobius-hotline-server -api-addr 127.0.0.1:5503
```

The API serves plain HTTP. Bind it to a loopback or private address, or put it behind a reverse
proxy that adds TLS.

## Authentication

Set `-api-key` to require a key on every request:

```bash
mobius-hotline-server -api-addr 127.0.0.1:5503 -api-key your-secret-key
```

Send the key in the `X-API-Key` header:

```bash
curl -H "X-API-Key: your-secret-key" localhost:5503/api/v1/stats
```

Without `-api-key`, the API accepts every request.

## Endpoints

### Users

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/api/v1/online` | List online users with their login, nickname, and IP address |
| `POST` | `/api/v1/ban` | Ban by username, nickname, or IP |
| `POST` | `/api/v1/unban` | Remove a ban |
| `GET` | `/api/v1/banned/ips` | List banned IP addresses |
| `GET` | `/api/v1/banned/usernames` | List banned usernames |
| `GET` | `/api/v1/banned/nicknames` | List banned nicknames |

### Server

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/api/v1/stats` | Server statistics |
| `POST` | `/api/v1/reload` | Reload the agreement, message board, threaded news and feed mappings, ban list, banners, and TLS certificate (same as `SIGHUP`) |
| `POST` | `/api/v1/shutdown` | Send the request body to connected users as a message, then shut down |

Reload applies [`NewsFeeds`](feed-backed-news.md) from `config.yaml` along with
`ThreadedNews.yaml`. Other settings in `config.yaml` require a restart. The API returns
HTTP 200 even if a component fails to reload. Check the server log for errors.

## Examples

List online users:

```bash
curl localhost:5503/api/v1/online
```

Ban a user:

```bash
curl -X POST -H "Content-Type: application/json" \
  -d '{"username":"baduser"}' \
  localhost:5503/api/v1/ban
```

Get server stats:

```bash
curl localhost:5503/api/v1/stats | jq .
```

Shut down with a message:

```bash
curl -X POST -d 'Server maintenance' localhost:5503/api/v1/shutdown
```

## Optional Redis backend

By default Mobius keeps the ban list in `Banlist.yaml` in the configuration directory, and the
online user list in memory. To keep both in Redis instead, pass a Redis address:

| Flag | Default | Description |
|------|---------|-------------|
| `-redis-addr` | | Redis address, such as `localhost:6379`. Enables the Redis backend. |
| `-redis-password` | | Redis password, if required |
| `-redis-db` | `0` | Redis database number |

```bash
mobius-hotline-server -api-addr 127.0.0.1:5503 -redis-addr localhost:6379
```

With Redis enabled:

- Bans are stored in Redis, and `Banlist.yaml` is not read.
- Online users are tracked in the `mobius:online` Redis set, which `/api/v1/online` reads.
  Mobius clears that set at startup to discard state from a previous run.
- The server exits at startup if it cannot reach Redis.
