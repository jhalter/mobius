# File search

A client can search for a file or folder by name anywhere under the current folder.
Mobius searches an in-memory index and returns the matching names, parent paths and
file information in one reply. For example, a search for `readme` can find both
`Docs/ReadMe.txt` and `Software/ReadMe.txt` without downloading every folder listing.

Mobius implements the [File Search draft](https://github.com/fogWraith/Hotline/pull/11).
Search is available only when both sides confirm support at login. Other clients can browse as usual.

## Server configuration

Search is enabled by default for local disk and [Cloudflare R2](r2-file-store.md).
The memory backend does not support it. These are the defaults in
[`config.yaml`](../cmd/mobius-hotline-server/mobius/config/config.yaml), even when both
settings are omitted.

```yaml
EnableFileSearch: true
FileSearchIndexRefreshInterval: 0
```

Set `EnableFileSearch: false` to disable both search and indexing. **Restart Mobius
after changing either setting.** The server builds the default library's index at
startup, even if no client has requested a search.

### Keeping results current

- **Changes made through Mobius.** The next search applies pending uploads, renames,
  deletions and fork changes to the affected paths. A single upload does not rescan the
  library. Moving a folder may require a scan of its new subtree.
- **Changes made outside Mobius.** With the default interval of `0`, newly added files
  may be missing and old names may still appear until you restart. If you also manage the
  library through the filesystem or an R2 sync tool, set `FileSearchIndexRefreshInterval`
  to a positive duration such as `5m`. Mobius then refreshes the default library in the
  background. Other account libraries refresh on the first search after the interval.
- **Configuration reloads.** Neither `SIGHUP` nor `POST /api/v1/reload` rebuilds the index.
  The next search applies any updated `IgnoreFiles` patterns. To pick up external file
  changes immediately, restart the server.

Mobius keeps up to eight library roots in memory. It indexes account-specific roots on
first use and evicts the least recently used idle root when necessary. A change to the
root itself or a backlog beyond 100,000 changed paths triggers a full rebuild. The
index disappears when the server stops.

### R2 requests

Each build or scheduled refresh lists the library prefix with paginated `ListObjectsV2`
requests. Mobius derives folders and file sizes from that listing without downloading
file contents. Scheduled refreshes incur LIST requests even when the server is idle.

For a complete index, ordinary uploads, renames and deletions require no extra HEAD or
LIST requests for indexing. Missing metadata or a truncated index can require HEAD
requests. If a matching file has a Mac information fork, Mobius reads that sidecar on
demand and caches its type and creator codes for the life of the snapshot.

## Search from the terminal client

The [Mobius terminal client](https://github.com/jhalter/mobius-hotline-client#file-search)
offers File Search automatically on every connection. Connect to the server and accept
any agreement. Press **Ctrl+F** for Files, then **s**. Type part of a name and press
**Enter** to search the current folder and its subfolders. Press `/` to filter only the
current listing.

| Key in results | Action |
| --- | --- |
| Enter | Open the selected folder or download the file |
| Tab | Show info |
| Space | Quickview a file |
| Ctrl+D | Download a file or folder |
| s | Refine the query, especially after a partial reply |
| Esc | Return to the original listing or stop waiting for a reply |

If **s** is unavailable, the server may not have confirmed File Search. On Mobius,
check that `EnableFileSearch` is enabled and the server uses local disk or R2. Restart
the server after changing these settings, then reconnect.

## Matching and visibility

Mobius matches a literal substring of the listed name, ignoring case. Spaces at either
end of a query count. Search respects the account's library root, `IgnoreFiles` and
Drop Box permissions. A restricted Drop Box may appear as an empty folder. Searching
inside it returns the same error as searching inside a missing folder. Mobius skips
aliases, companion files and partial uploads. Opening or downloading a result checks
access again.

Files of 4 GiB or more appear only when both sides negotiate Large Files. This includes
the resource fork. Excluding those files or other hidden entries does not mark a search
incomplete.

## Limits and partial results

A reply contains at most 200 matches and a 60 KiB body. A search that reaches a reply
limit or runs out of time can return partial results, even with zero matches. Try a more
specific name or start in a smaller folder.

Mobius indexes up to 100,000 scanned entries and 100,000 nodes per root, including
implicit folders, to a depth of 256 levels. If the index is truncated, results are
partial and omit folder matches because child counts may be inaccurate. Narrowing a
query cannot recover entries missing from the index. On R2, checking resource fork
sizes beyond the cutoff can add up to 200 HEAD requests per search.

Mobius allows one active search per connection and four per server. When a client
refines a search, Mobius stops the earlier search and returns the matches found so
far under its original transaction ID, with the incomplete flag set. Only the newest
request waits for the slot. A superseded request that never started gets an empty
incomplete reply. Pressing **Esc** alone stops the client waiting for results.

A full server or a wait of more than five seconds for the index can yield Busy (4).
A shared index build can continue for up to two minutes. Blocking filesystem calls
can extend these deadlines.

## Allocation and discovery

| Purpose | Decimal | Wire value | Status |
| --- | ---: | --- | --- |
| Login field DATA_CAPABILITIES | 496 | 01f0 | Existing community convention |
| File search capability, zero-based bit 21 | 2097152 | 00200000 | Reserved for File Search |
| Search Files request type | 1030 | 0406 | Reserved for File Search |
| Binary result field DATA_FILE_SEARCH_RESULT | 1072 | 0430 | Reserved for File Search |
| Failure reason DATA_FILE_SEARCH_ERROR | 1073 | 0431 | Reserved for File Search |
| Large Files capability, bit 0 | 1 | 0001 | Existing community convention |
| File size companion DATA_FILESIZE64 | 497 | 01f1 | Existing community convention |

The terminal client offers File Search and Large Files together in one Login field
(`01f0 0004 00200001`). Mobius confirms each capability independently. A server with
search disabled can still confirm Large Files. Mobius omits the field for a classic
client that sends no capabilities.

Each connection negotiates again. If a peer repeats the capabilities field, Mobius uses the last occurrence. It accepts any width and reads the low 64 bits. The sender uses the narrowest of 2, 4 or 8 bytes. Only send 1030 after mutual confirmation and any required agreement. Use an ordinary nonzero transaction ID for each request. Replies may arrive out of order.

### Request and response

| Direction | Field | Count | Meaning |
| --- | --- | --- | --- |
| Request 1030 | 201 FileName | 1 | Literal substring, 1–255 encoded bytes, no NUL or all-whitespace query. |
| Request 1030 | 202 FilePath | 0 or 1 | Account-relative scope. Omit or use `00 00` for the root. An empty payload is malformed. |
| Success | 113 Options | 1 | Bit 0 marks an incomplete reply, even if there are no hits. |
| Success | 1072 FileSearchResult | 0 or more | A binary field list per hit, with its own count. |
| Failure | 100 Error | 1 | Display text in the session encoding. |
| Failure | 1073 FileSearchError | 1 | Unsigned 16-bit reason, big-endian. |
| Inside 1072 | 202 FilePath | 1 | Full account-relative parent. |
| Inside 1072 | 200 FileNameWithInfo | 1 | Directory entry with a 32-bit file size or folder child count. |
| Inside 1072 | 497 FileSize64 | 0 or 1 | Required immediately after field 200 for every file in Large File mode, absent otherwise and for folders. |

Use the listed name and parent bytes for later file requests. Keep components separate. Each name and path component occupies 1–255 encoded bytes. The filename comparison uses NFC, Unicode full default case folding and NFC again on the name as listed to the client. Leading and trailing spaces are significant. Mac Roman is the default. For UTF-8 libraries, configure [text encoding](text-encoding.md) on both ends.

File sizes match Get File Name List (200), including the resource fork. With Large Files,
field 200 holds the size clamped to `0xffffffff` and field 497 carries the full size.
Otherwise files above that limit are excluded from both hits and folder counts.
Mobius sends a zero creator for folders. Clients recognise them by type `fldr` alone.

A nonzero header error code means failure. Mobius sends 1. The Go client's
`hotline.FileSearchError.Reason` distinguishes general failure (1), invalid request (2),
unavailable folder (3), busy (4) and policy refusal (5). A missing or unknown reason
means general failure. Only Busy suggests a retry.

The [Go wire examples](https://github.com/jhalter/hotline/blob/master/testdata/file-search.json) contain all six draft packets, including the 4 GiB and Busy replies. `TestSearchVectors` checks their exact bytes. The protocol allows up to 65,535 payload bytes per result and 65,534 results alongside Options. Mobius applies [smaller limits](#limits-and-partial-results).

## Development

The [Go client example](https://github.com/jhalter/hotline#file-search) shows how to
check the negotiated capabilities and search a folder. From the Mobius repository root,
run the search tests and the benchmark for a warm index of 100,000 entries with these commands.

```sh
go test -race -run 'Test(FileSearch|SearchBudgets)' ./internal/mobius
go test -run '^$' -bench BenchmarkFileSearchWarmIndex -benchmem ./internal/mobius
```

The R2 tests use a local S3 fixture and require no credentials or bucket.
