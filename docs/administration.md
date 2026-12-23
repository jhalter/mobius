# Server administration

This guide covers running a Mobius server day to day: managing accounts, giving accounts their own
file libraries, setting up Drop Boxes, and applying changes.

## User accounts

A new configuration has two accounts:

| Login | Password |
|-------|----------|
| `guest` | none |
| `admin` | `admin` |

Change the `admin` password before you open the server to anyone else. The server logs a warning
at startup while the default password is still set.

Create, edit, and delete accounts from a Hotline client while logged in as an account with account
administration permissions. Accounts are stored as one YAML file per account in the `Users`
directory of the configuration directory. Avoid editing these files by hand, except to set
`FileRoot`.

## Separate file libraries for accounts

By default every account sees the server's file library, set by `FileRoot` in `config.yaml`. To
give an account its own library, set `FileRoot` in that account's YAML file in `Users`:

```yaml
FileRoot: "Files-alice"
```

An empty value uses the server's library. How the path is read depends on the file storage
backend:

- With the default `os` backend, a relative path starts at the configuration directory, and an
  absolute path is used as is.
- With the `memory` or [`r2`](r2-file-store.md) backend, a relative path is a path in the store's
  namespace.

Restart the server after changing `FileRoot`.

## Drop Boxes

A Drop Box is a folder that users can upload to without seeing what others have uploaded. Any
folder whose name contains `Drop Box`, in any case, is a Drop Box.

- Accounts with the corresponding upload permission can upload to it.
- Accounts without the `ViewDropBoxes` permission see the folder in its parent listing with an
  item count of zero. They cannot list, inspect, preview, or download its contents, and
  downloading a parent folder skips it.
- Accounts with `ViewDropBoxes` still need the usual file or folder download permission to
  download from it.

## Flood protection

A client that sends more than `MaxTransactionsPerMinute` transactions in a minute is told so and
disconnected, and its IP address is banned for 30 minutes. The default, 120, is the original
Hotline server's limit. Set it to `0` in `config.yaml` for no limit.

The limit applies to each session, whatever its account, and counts everything a client sends:
chat, folder listings, download requests, keepalives, and so on. File contents are not counted.

The ban covers the whole address, so it also affects other users behind the same router, and
every user if clients reach the server through a proxy that hides their addresses. Raise or turn
off the limit in that case. To lift a ban early, use the [HTTP API](http-api.md) to unban the
address, or edit `Banlist.yaml` and reload.

## Applying changes

Only `NewsFeeds` can be reloaded from `config.yaml`. Restart the server to apply other settings.

Send `SIGHUP`, or use [`POST /api/v1/reload`](http-api.md), to reload these without a restart:

- the agreement
- the message board
- threaded news and [feed mappings](feed-backed-news.md)
- the ban list
- [banners](banners.md)
- the [TLS](tls.md) certificate
