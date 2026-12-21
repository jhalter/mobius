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

## Applying changes

Restart the server after editing `config.yaml`.

Send `SIGHUP`, or use [`POST /api/v1/reload`](http-api.md), to reload these without a restart:

- the agreement
- the message board and threaded news
- the ban list
- [banners](banners.md)
- the [TLS](tls.md) certificate
