# Hotline file search — private pilot

This local experiment covers recursive filename search in Mobius, the Go Hotline library and the Mobius terminal client. Mobius enables search by default on OS and R2 storage, including when the setting is absent. To disable indexing and search, set `EnableFileSearch: false` and restart the server. The terminal client still requires an allowlisted server. Keep these changes, examples and packet samples private.

This version implements the revised File Search draft. Upgrade both ends together. The previous prototype used the same capability bit but sent binary results in text field 101. Mixing builds can make a successful search appear empty.

## Try the pilot on loopback

The server and terminal client pin the same private revision of `github.com/jhalter/hotline`. These commands assume sibling checkouts of `mobius`, `go-hotline` and `mobius-hotline-client` with dependencies cached locally. Start in the Mobius server directory. If the private library is missing from the cache, use a local Go workspace containing all three checkouts.

```sh
export GOPROXY=off
go test -run 'Test(FileSearch|SearchBudgets)' ./internal/mobius
(cd ../go-hotline && go test -run 'Test(CapabilityLogin|Search|MalformedSearch|FileSearch)' .)
(cd ../mobius-hotline-client && go test -run 'Test(FileSearch|Search)' ./internal)
```

Use a separate server configuration directory with a test account. For example, copy `internal/mobius/test/config` to a temporary directory and replace its `config.yaml` with the following settings. Create a file such as `Files/Docs/ReadMe.txt` under that directory. This example uses the local OS file store. Restart after changing `EnableFileSearch`.

```yaml
Name: Private Pilot
Description: Local file search test
FileRoot: Files
EnableFileSearch: true
FileSearchIndexRefreshInterval: 0
EnableTrackerRegistration: false
EnableBonjour: false
Trackers: []
```

Run `go run ./cmd/mobius-hotline-server -interface 127.0.0.1 -bind 5500 -config "$PILOT_DIR"` with `PILOT_DIR` set to the copied directory. In the other shell, use a separate client YAML file.

```yaml
Username: Tester
IconID: 414
FileSearchServers: ["127.0.0.1:5500"]
DisableUpdateCheck: true
Trackers: []
Bookmarks: []
```

In the `mobius-hotline-client` directory, run `go run . -config "$CLIENT_YAML"` with `CLIENT_YAML` set to that file. Connect directly to `127.0.0.1:5500` as guest and accept the agreement. The allowlist matches the exact address after the client supplies a missing port (5500 for plain TCP or 5600 for TLS). Use the server's filename encoding.

Press **Ctrl+F** for Files, then **s**. Enter `readme` and press **Enter**. The search covers the current folder and its descendants. **/** still filters the current listing locally.

| Key in results | Action |
| --- | --- |
| Enter | Open the selected folder or download the file |
| Tab | Show info |
| Space | Quickview a file |
| Ctrl+D | Download a file or folder |
| s | Refine the query, especially after a partial reply |
| Esc | Return to the original listing or stop waiting for a reply |

Esc cancels the local wait. There is no cancel packet. The server may still be working until it hits a limit or the connection closes. Reconnecting clears search state and renegotiates support.

### Check a large file

In the copied test directory, create a sparse file with a logical size of exactly 4 GiB. The command uses exclusive creation to protect existing files.

```sh
python3 -c 'import sys
with open(sys.argv[1], "xb") as f:
    f.truncate(1 << 32)' "$PILOT_DIR/Files/Boundary.img"
```

Search for `boundary`. With both capabilities active, the file appears and **Tab** shows its information. A client that offers only search sees no match for that file and no incomplete flag from this exclusion. The `TestFileSearchLargeFiles` test covers both sessions, including a file that crosses the boundary only when its resource fork is counted.

## Allocation and discovery

| Purpose | Decimal | Wire value | Status |
| --- | ---: | --- | --- |
| Login field DATA_CAPABILITIES | 496 | 01f0 | Existing community convention |
| File search capability, zero-based bit 21 | 2097152 | 00200000 | Provisional |
| Search Files request type | 1030 | 0406 | Provisional |
| Binary result field DATA_FILE_SEARCH_RESULT | 1072 | 0430 | Provisional |
| Large Files capability, bit 0 | 1 | 0001 | Existing community convention |
| File size companion DATA_FILESIZE64 | 497 | 01f1 | Existing community convention |

On an allowlisted address the terminal client offers File Search and Large Files together in one Login field (`01f0 0004 00200001`). Elsewhere the terminal client offers Large Files alone, as it did before the pilot. Mobius confirms the supported subset. Large Files is independent of `EnableFileSearch`. The OS and R2 stores offer search when enabled. The memory store does not. The server omits the field for a classic client.

Each connection negotiates again. Both peers use the ordinary last-field rule for repeated fields, accept any width and read the low 64 bits. The sender uses the narrowest of 2, 4 or 8 bytes. Only send 1030 after mutual confirmation and any required agreement. Use an ordinary nonzero transaction ID for each request. Replies may arrive out of order.

## Request and response

| Direction | Field | Count | Meaning |
| --- | --- | --- | --- |
| Request 1030 | 201 FileName | 1 | Literal substring, 1–255 encoded bytes, no NUL or all-whitespace query. |
| Request 1030 | 202 FilePath | 0 or 1 | Account-relative scope. Omit or use `00 00` for the root. An empty payload is malformed. |
| Success | 113 Options | 1 | Bit 0 marks an incomplete reply, even if there are no hits. |
| Success | 1072 FileSearchResult | 0 or more | A binary field list per hit, with its own count. |
| Inside 1072 | 202 FilePath | 1 | Full account-relative parent. |
| Inside 1072 | 200 FileNameWithInfo | 1 | Directory entry with a 32-bit file size or folder child count. |
| Inside 1072 | 497 FileSize64 | 0 or 1 | Required immediately after field 200 for every file in Large File mode, absent otherwise and for folders. |

Use the listed name and parent bytes for later file requests. Keep components separate. Each name and path component occupies 1–255 encoded bytes. The filename comparison uses NFC, Unicode full default case folding and NFC again on the name as listed to the client. Leading and trailing spaces are significant. Mac Roman is the default. Set both ends to UTF-8 to test a UTF-8 file library.

With Large Files, field 200 holds the size clamped to `0xffffffff`. Field 497 carries the exact unsigned 64-bit size including the resource fork. Without it, files above that limit are excluded from both hits and folder counts. A busy server may answer with error code 4. Only display the error text from field 100. Use `hotline.ReplyError.Code` to distinguish general failure (1), invalid request (2), unavailable folder (3), busy (4) and policy refusal (5).

The shared Go fixtures in `go-hotline/testdata/file-search.json` contain all six draft packets, including the 4 GiB and Busy replies. `TestSearchVectors` checks their exact bytes. A result has at most 65,535 payload bytes and one reply can carry at most 65,534 hits alongside Options.

### Go client

For a known pilot server, offer `hotline.Config{Login: "guest", Capabilities: hotline.CapabilityFileSearch | hotline.LargeFiles}` to `hotline.Dial`. Start `go client.Serve(ctx)` and complete the usual agreement flow. With a running session, a scoped search needs just the following code.

```go
if client.Capabilities().Has(hotline.CapabilityFileSearch) {
    searchCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
    defer cancel()
    result, err := client.SearchFiles(searchCtx, hotline.FileSearch{
        Query: []byte("readme"), Path: hotline.FilePath{"Docs"},
    })
    if err != nil {
        return err
    }
    for _, hit := range result.Hits {
        fmt.Printf("%q %q (%d)\n", hit.Parent, hit.Item.Name, hit.Size())
    }
    if result.Incomplete {
        fmt.Println("Partial results. Try a narrower search.")
    }
}
```

`Client.SearchFiles` validates results using the negotiated mask. Use `hit.Size()` for the full file size or folder count. For raw transactions, pass the session mask to `hotline.ParseFileSearchResultsWithCapabilities`.

### Mobius filename index

With `EnableFileSearch` enabled, Mobius builds an in-memory index of the default file root in the background at startup. It caches up to eight configured library roots, building account-specific roots on first use and evicting the least recently used idle root when necessary. The index disappears when the server stops.

Each snapshot contains a sorted directory tree with the listed names, folded search text and file sizes including resource forks. A search scans the selected subtree in memory, depth first in stored-name order. It resolves the scope using exact listing bytes. Mobius compiles the IgnoreFiles patterns once and caches the decision for each indexed name. Changing the patterns on reload makes the next search recheck each name it visits. Unrelated reloads keep these decisions. Every search still checks the current account, Drop Box permission and Large Files negotiation. A restricted Drop Box may appear as an empty folder. Its contents stay hidden. The pilot skips aliases, companion files, partial uploads and unreachable names. A settings reload or account replacement during a query invalidates the reply. Subsequent file operations still check access independently.

Mobius records changed paths in each affected root. The next search applies those changes together, including any fork updates. Readers share the unchanged parts of the tree. A file upload, rename or deletion does not rescan the library. Moving a folder can scan the destination subtree. A change to the root itself or a backlog exceeding 100,000 paths triggers a full rebuild.

Timed refreshes are off by default. With `FileSearchIndexRefreshInterval: 0` or the setting omitted, edits made outside Mobius can remain invisible until a restart. SIGHUP and the reload API do not rebuild the index.

To pick up external edits, set `FileSearchIndexRefreshInterval: 5m` or another positive duration and restart. The default root refreshes in the background. Account-specific roots refresh on their first search after that interval. Readers can use the previous snapshot during a scheduled refresh if no Mobius writes have occurred.

### R2

Use the existing `-file-store r2` option with the same search setting. The backend reads `R2_BUCKET`, `R2_ACCESS_KEY_ID`, `R2_SECRET_ACCESS_KEY` and either `R2_ACCOUNT_ID` or `R2_ENDPOINT` from the environment. With `R2_PREFIX=site` and `FileRoot: Files`, the server indexes objects under `site/Files/`. Use a dedicated private test prefix.

Each rebuild makes a paginated ListObjectsV2 pass over that prefix, including empty folder markers. It derives intermediate folders and file sizes from the listing. The server does not fetch file contents. If a matching file has a Mac information fork, the server reads that sidecar on demand and caches the type and creator codes for the snapshot. Repeated queries reuse the index. The index uses the lengths of successful uploads and the source size already checked by an R2 rename. It tracks folder markers and the sizes of sidecars even when they arrive before their data file. With a complete index, ordinary file uploads, renames and deletions add no HEAD or LIST requests for indexing. Missing metadata or a truncated index can still require HEAD requests. Enabling timed refreshes adds periodic LIST costs even when the server is idle.

To test without credentials or a bucket, run `go test -race -run 'TestFileSearch(R2|Index|Truncated|IgnoreCache)' ./internal/mobius` from the server directory. These tests use a local S3 fixture and cover pagination, request counts, uploads, changes during a build, shutdown, IgnoreFiles reloads and recovery after a failed listing. The 100-upload test covers direct writes, streamed writes and resumed uploads. Run `go test -run '^$' -bench BenchmarkFileSearchWarmIndex -benchmem ./internal/mobius` to measure warm searches across 100,000 synthetic entries.

### Limits

Each connection may have one search in progress, with four per server. A client waits up to five seconds for an index before receiving Busy (4). A shared build can continue for up to two minutes. Blocking filesystem calls can extend these deadlines. A failed listing discards the failed build, and a later request can retry.

A root is limited to 100,000 scanned entries, 100,000 nodes including implicit folders and 256 levels. Searches of a truncated index report incomplete results and omit folder hits because the child counts are unreliable. A narrower query cannot recover entries missing from the index. For a matching file whose resource fork could have fallen beyond the cutoff, Mobius checks the fork size separately and caches the answer. This can add up to 200 HEAD requests per search on R2. Each reply is also limited to 200 hits, a 60 KiB body and the protocol field size. Hitting a reply limit or running out of query time marks the reply incomplete.

For interoperability, check classic login in both directions, unsupported and unsolicited offers, scoped and root searches, duplicate basenames, accented names, protected subtrees, empty and partial replies, malformed nested fields, concurrency and reconnects. The Go tests cover these behaviors without a tracker or public server.

## Classic compatibility

On loopback, the local compatibility checker ran the `login`, `login2`, `agree`, `files` and `dropbox` suites with both 1.2.3 and 1.9.1 client profiles. It compared the Large Files baseline (`f8c074f`) and the search-enabled server separately with recorded Hotline Connect Server 1.9.1 responses. Both runs produced the same 949 findings, including 19 unclassified differences in the existing long-password login case. No findings were unique to the pilot.
