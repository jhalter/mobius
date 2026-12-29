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

As on the original servers, the first 31 bytes of a password count: what a client sends beyond
them is ignored, when a password is set and at login. An account whose longer password was set
on an earlier version still logs in with that password in full.

Create, edit, and delete accounts from a Hotline client while logged in as an account with account
administration permissions. Accounts are stored as one YAML file per account in the `Users`
directory of the configuration directory. Edit these files by hand only to set
`HideFromUserList` or `FileRoot`.

Logins are case-insensitive. If you create `Bob`, users can sign in as `bob` or `BOB`.
Mobius keeps the spelling `Bob` until you rename the account. Display names are independent
of logins.

If two files have the same `Login` ignoring case, Mobius stops at startup and reports both
files before migrating any accounts. To keep both accounts, give one a distinct `Login` and
rename its file to match. If one file is a backup, move it outside `Users`.

## Hide an account from the user list

To let a bot or service connect without announcing each login and logout, set `HideFromUserList`
in its account file in `Users`. Put it at the top level alongside `Login` and `Access`.

```yaml
HideFromUserList: true
```

Restart the server after editing the file. The default is `false`. The legacy `ShowInList`
access bit has no effect on visibility.

Mobius omits every session on this account from the Hotline user list and the user count
sent to trackers. Clients receive no notices when these sessions join, change names or
icons, go idle, return, or leave.

Sessions still appear in server logs and the administration API and count toward connection
limits.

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

## Aliases that lead outside the file library

With the default `os` backend, the server reads and changes files only inside the file library:
the `FileRoot` in `config.yaml` and the `FileRoot` of each account. The operating system holds
it to those folders, so no path in a request can reach a file outside them.

An alias (symbolic link) that you place in the library is part of it, wherever it leads: the
server follows it to another folder or disk without any setting. Everything in the folder that
it leads to can then be reached through the alias, with the permissions of the account that
follows it, so link the smallest folder that will do. Aliases that users make through Hotline
lead only to items that are already in the library.

Items cannot be moved between the library and a folder that an alias leads out to; upload or
download them instead.

## Drop Boxes

A Drop Box is a folder that users can upload to without seeing what others have uploaded. Any
folder whose name contains `Drop Box`, in any case, is a Drop Box.

- Accounts with the corresponding upload permission can upload to it.
- Accounts without the `ViewDropBoxes` permission see the folder in its parent listing with an
  item count of zero, and it looks empty when they open it. They cannot list, inspect, preview,
  or download its contents, and downloading a parent folder skips it.
- Accounts with `ViewDropBoxes` still need the usual file or folder download permission to
  download from it.

Only the names in the path that a user asks for count, not where an alias in it leads:

- An alias to a folder is a Drop Box if its own name contains `Drop Box`, whatever the folder it
  leads to is called.
- An alias with any other name is an ordinary item, also if it leads to a Drop Box or to
  something in one. Whatever it leads to can be read and changed through it with the usual
  permissions, so place such an alias only to publish what it leads to. Accounts without
  `ViewDropBoxes` cannot make one: they can make no alias of a Drop Box or of anything in it.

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

Finish editing the files, then send `SIGHUP` or call [`POST /api/v1/reload`](http-api.md).
Both use the same reload operation. Connected clients and active transfers stay online.

| Setting in `config.yaml` | When the change takes effect |
| --- | --- |
| `MaxDownloads`, `MaxDownloadsPerClient` | Increasing a limit immediately admits eligible queued downloads. Lowering it lets transfers holding a slot finish before admitting more. |
| `MaxConnectionsPerIP` | The next connection from an address counts all those already open from it, logged in or not. |
| `MaxTransactionsPerMinute` | Each session starts a fresh counting window on its next request if the limit changed. |
| `IgnoreFiles` | The next directory listing or file search uses the new regular expressions, including for folder item counts. These filters control visibility only. |
| `BannerFile`, `BannerDirectory`, `BannerURL` | New sessions get the updated [banner and link](banners.md). |
| `Trackers`, `EnableTrackerRegistration` | Changes wake the registration loop immediately when enabled. Removed or disabled registrations expire on the tracker. |
| `Name`, `Description` | New logins receive the server name. Enabled trackers receive both fields on the next registration, triggered immediately by a change. |
| `NewsDateFormat`, `NewsDelimiter` | The next message board post uses the new date format and post template. Existing posts stay intact. |
| `NewsFeeds` | The server loads [feed mappings](feed-backed-news.md) together with the threaded news tree. Opening a category checks its source. |

Mobius reads and validates `config.yaml` once per reload. Invalid settings leave the previous
settings, banners and threaded news active. If the settings are valid, the banner and threaded
news each load independently and keep their last working data on failure. The agreement,
message board, file-based ban list and [TLS certificate](tls.md) reload independently of
`config.yaml`. Check the API results or the server log for failures.

Restart to change `FileRoot`, `Encoding`, `PreserveResourceForks`, Bonjour settings or the name
advertised by Bonjour. Listener addresses, storage backends, TLS paths and other command-line
options also require a restart. Reload does not reread account files.

Changing `EnableFileSearch` or `FileSearchIndexRefreshInterval` requires a restart.
Reload does not rebuild the [filename index](file-search.md#keeping-results-current).
