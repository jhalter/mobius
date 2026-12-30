package mobius

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/charmap"
)

func searchClient(t *testing.T, s *e2eServer) *hotline.Client {
	t.Helper()
	return searchClientWith(t, s, hotline.CapabilityFileSearch)
}

func searchClientWith(t *testing.T, s *e2eServer, caps hotline.Capabilities) *hotline.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	c, err := hotline.Dial(ctx, s.addr, hotline.Config{Login: "guest", Capabilities: caps | 1<<50})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	go func() { _ = c.Serve(ctx) }()
	_, err = c.Do(ctx, hotline.NewTransaction(hotline.TranAgreed, hotline.NewField(hotline.FieldUserName, []byte("Search")), hotline.NewField(hotline.FieldUserIconID, []byte{0, 128})))
	require.NoError(t, err)
	return c
}

func TestFileSearchNegotiation(t *testing.T) {
	s := startE2EServerWith(t, func(cfg *Config) { cfg.EnableFileSearch = false })
	require.Nil(t, s.srv.filenames)
	c := searchClient(t, s)
	require.Zero(t, c.Capabilities())
	require.Nil(t, c.LoginReply().Field(hotline.FieldCapabilities).Data)
	_, err := c.SearchFiles(t.Context(), hotline.FileSearch{Query: []byte("foo")})
	require.Error(t, err)
	for _, store := range []FileStore{NewMemFileStore(), &R2FileStore{}} {
		srv, err := NewServer(WithConfig(Config{EnableFileSearch: true}), WithFileStore(store))
		require.NoError(t, err)
		got := srv.negotiatedCapabilities(&Transaction{Fields: []hotline.Field{hotline.CapabilityFileSearch.Field()}})
		if _, ok := store.(*R2FileStore); ok {
			require.Equal(t, hotline.CapabilityFileSearch, got)
		} else {
			require.Zero(t, got)
		}
	}
}

func TestFileSearchSession(t *testing.T) {
	s := startE2EServerWith(t, func(cfg *Config) { cfg.IgnoreFiles = []string{"^Ignore"} })
	root := filepath.Join(s.cfgDir, "Files")
	for _, name := range []string{"Docs/ReadMe.txt", "Other/readme.txt", "ReadMe/Manual", "Ignore/ReadMe", "Drop Box/ReadMe", "Docs/IgnoreReadme", "Docs/.info_ReadMe2", "Docs/Readme.incomplete", "Docs/Café.txt"} {
		file := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0755))
		require.NoError(t, s.srv.FS.WriteFile(file, []byte("file"), 0644))
	}
	_ = os.Symlink(root, filepath.Join(root, "Loop"))
	classic := connectE2E(t, s.addr, "guest", "")
	require.Nil(t, classic.client.LoginReply().Field(hotline.FieldCapabilities).Data)
	requireError(t, ErrMsgUnknownTransaction, classic.roundTrip(newReq(hotline.TranSearchFiles)))
	c := searchClient(t, s)
	require.Equal(t, hotline.CapabilityFileSearch, c.Capabilities())
	require.Equal(t, []byte{0, 32, 0, 0}, c.LoginReply().Field(hotline.FieldCapabilities).Data)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	find := func(query string, path ...string) hotline.FileSearchResults {
		t.Helper()
		got, err := c.SearchFiles(ctx, hotline.FileSearch{Query: []byte(query), Path: path})
		require.NoError(t, err)
		return got
	}
	r := find("READme")
	require.False(t, r.Incomplete)
	require.Len(t, r.Hits, 3)
	require.Equal(t, hotline.FilePath{"Docs"}, r.Hits[0].Parent)
	require.Equal(t, uint32(4), r.Hits[0].Item.Size)
	require.Equal(t, hotline.FilePath{"Other"}, r.Hits[1].Parent)
	require.Equal(t, fileTypeFLDR, r.Hits[2].Item.Type)
	require.Equal(t, uint32(1), r.Hits[2].Item.Size)
	require.Len(t, find("readme", "Docs").Hits, 1)
	require.Len(t, find("caf\x8e").Hits, 1)
	require.Empty(t, find("*.txt").Hits)
	// 0xCA is NO-BREAK SPACE in Mac Roman. Its raw byte is not ASCII whitespace.
	_, err := c.SearchFiles(ctx, hotline.FileSearch{Query: []byte{0xca}})
	requireSearchCode(t, err, hotline.SearchInvalidRequest)
	for _, bad := range []string{"Ignore", "Drop Box", "Loop", "..", "Missing"} {
		_, err := c.SearchFiles(ctx, hotline.FileSearch{Query: []byte("readme"), Path: hotline.FilePath{bad}})
		require.ErrorContains(t, err, searchNotFound)
		requireSearchCode(t, err, hotline.SearchFolderUnavailable)
	}
	failure, err := c.Do(ctx, newReq(hotline.TranSearchFiles))
	require.ErrorContains(t, err, searchBadQuery)
	_, err = hotline.ParseFileSearchResults(failure)
	requireSearchCode(t, err, hotline.SearchInvalidRequest)
	for i := 0; i < searchMaxHits; i++ {
		require.NoError(t, s.srv.FS.WriteFile(filepath.Join(root, fmt.Sprintf("limit%03d", i)), nil, 0644))
	}
	for _, name := range []string{"Ignorelimit", "Drop Box/limit"} {
		require.NoError(t, s.srv.FS.WriteFile(filepath.Join(root, name), nil, 0644))
	}
	r = find("limit")
	require.False(t, r.Incomplete)
	require.Len(t, r.Hits, searchMaxHits)
	require.NoError(t, s.srv.FS.WriteFile(filepath.Join(root, "limit-extra"), nil, 0644))
	r = find("limit")
	require.True(t, r.Incomplete)
	require.Len(t, r.Hits, searchMaxHits)
}

func TestSearchBudgets(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "foo"), nil, 0644))
	disk := NewOSFileStore(root)
	cc := &ClientConn{Server: &Server{searchSlots: make(chan struct{}, 1)}, fileSearch: true}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	q := fileSearch{cc: cc, ctx: ctx}
	err := disk.indexFiles(ctx, root, &indexBuilder{})
	require.ErrorIs(t, err, errSearchLimit)
	cc.disconnected.Store(true)
	require.True(t, q.stopped())
	cc.disconnected.Store(false)
	cancel()
	require.True(t, q.stopped())
	cc.Server.TextDecoder = charmap.Macintosh.NewDecoder()
	req := &Transaction{ID: 42, Type: hotline.TranSearchFiles, Fields: []hotline.Field{hotline.NewField(hotline.FieldFileName, []byte("abc"))}}
	cc.Server.searchSlots <- struct{}{}
	busy := HandleSearchFiles(cc, req)[0]
	require.Equal(t, searchBusy, string(busy.Fields[0].Data))
	requireSearchFailure(t, busy, hotline.SearchBusy)
	require.Nil(t, cc.searchCancel)
}

func TestFileSearchReplacesWaitingRequest(t *testing.T) {
	// Simulate an active search blocked in a filesystem call and a waiting refinement.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cc := &ClientConn{
		Server: &Server{TextDecoder: charmap.Macintosh.NewDecoder()}, fileSearch: true,
		searchCancel: cancel, nextSearch: &searchRequest{t: &Transaction{ID: 2}},
	}
	req := &Transaction{ID: 3, Type: hotline.TranSearchFiles, Fields: []hotline.Field{hotline.NewField(hotline.FieldFileName, []byte("new"))}}
	replies := HandleSearchFiles(cc, req)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Same(t, req, cc.nextSearch.t)
	require.Len(t, replies, 1)
	require.Equal(t, uint32(2), replies[0].ID)
	wire := replies[0].wire()
	result, err := hotline.ParseFileSearchResults(&wire)
	require.NoError(t, err)
	require.True(t, result.Incomplete)
	require.Empty(t, result.Hits)
}

func TestFileSearchAccountRoot(t *testing.T) {
	root := t.TempDir()
	private := filepath.Join(root, "Personal")
	for _, name := range []string{"Café.txt", "Personal/Notes/Café.txt", "Personal/Drop Box/Café.txt"} {
		file := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0755))
		require.NoError(t, os.WriteFile(file, nil, 0644))
	}
	srv, err := NewServer(WithConfig(Config{FileRoot: root, Encoding: "utf8", EnableFileSearch: true}))
	require.NoError(t, err)
	cc := &ClientConn{Server: srv, Account: &Account{FileRoot: private}, Logger: NewTestLogger()}
	find := func() []hotline.FileSearchHit {
		t.Helper()
		reply := cc.runFileSearch(t.Context(), &Transaction{}, nil, "CAFE\u0301")
		wire := reply.wire()
		results, err := hotline.ParseFileSearchResults(&wire)
		require.NoError(t, err)
		require.False(t, results.Incomplete)
		return results.Hits
	}
	hits := find()
	require.Len(t, hits, 1)
	require.Equal(t, hotline.FilePath{"Notes"}, hits[0].Parent)
	var access hotline.AccessBitmap
	access.Set(hotline.AccessViewDropBoxes)
	cc.SetAccountAccess(access)
	hits = find()
	require.Len(t, hits, 2)
	require.Equal(t, hotline.FilePath{"Drop Box"}, hits[0].Parent)
}

func TestFileSearchDoesNotBlockSession(t *testing.T) {
	// Hold the shared index build while the client refines its search.
	f := &blockingSearchBucket{fakeS3: newFakeS3(), started: make(chan struct{}), release: make(chan struct{})}
	f.put("site/Files/ReadMe.txt", nil)
	store := newR2FileStore(f, f, "bucket", "site", t.TempDir())
	s := startE2EServerWithStore(t, func(c *Config) { c.FileRoot = "Files" }, store)
	c := searchClient(t, s)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	replies := make(chan *hotline.Transaction, 2)
	c.HandleFunc(hotline.TranSearchFiles, func(_ context.Context, _ *hotline.Client, reply *hotline.Transaction) ([]hotline.Transaction, error) {
		replies <- reply
		return nil, nil
	})
	send := func(query string) uint32 {
		t.Helper()
		req, err := (hotline.FileSearch{Query: []byte(query)}).Transaction()
		require.NoError(t, err)
		req.ID = c.NextID()
		require.NoError(t, c.Send(ctx, req))
		return req.ID
	}
	receive := func(id uint32) hotline.FileSearchResults {
		t.Helper()
		select {
		case reply := <-replies:
			require.Equal(t, id, reply.ID)
			results, err := hotline.ParseFileSearchResults(reply)
			require.NoError(t, err)
			return results
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return hotline.FileSearchResults{}
		}
	}
	first := send("txt")
	_, err := c.Do(ctx, hotline.NewTransaction(hotline.TranGetUserNameList))
	require.NoError(t, err)
	second := send("readme")
	partial := receive(first)
	require.True(t, partial.Incomplete)
	require.Empty(t, partial.Hits)
	close(f.release)
	result := receive(second)
	require.False(t, result.Incomplete)
	require.Len(t, result.Hits, 1)
	require.Equal(t, "ReadMe.txt", string(result.Hits[0].Item.Name))
	require.EqualValues(t, 1, f.calls.Load())
}

func requireSearchFailure(t *testing.T, reply Transaction, reason uint16) {
	t.Helper()
	wire := reply.wire()
	_, err := hotline.ParseFileSearchResults(&wire)
	requireSearchCode(t, err, reason)
}

func requireSearchCode(t *testing.T, err error, reason uint16) {
	t.Helper()
	var failure *hotline.FileSearchError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, uint32(1), failure.Code)
	require.Equal(t, reason, failure.Reason)
}

func TestFileSearchLargeFiles(t *testing.T) {
	s := startE2EServer(t)
	root := filepath.Join(s.cfgDir, "Files", "Sizes")
	require.NoError(t, os.MkdirAll(root, 0755))
	// Sparse data forks exercise both sides of the boundary without a large transfer.
	for name, n := range map[string]int64{"small.bin": 7, "limit.bin": math.MaxUint32, "large.bin": 1 << 32, "forked.bin": math.MaxUint32, ".rsrc_forked.bin": 2} {
		f, err := s.srv.FS.Create(filepath.Join(root, name))
		require.NoError(t, err)
		require.NoError(t, f.(interface{ Truncate(int64) error }).Truncate(n))
		require.NoError(t, f.Close())
	}
	for _, large := range []bool{false, true} {
		caps := hotline.CapabilityFileSearch
		if large {
			caps |= hotline.LargeFiles
		}
		c := searchClientWith(t, s, caps)
		require.Equal(t, caps, c.Capabilities())
		require.Equal(t, caps.Field(), *c.LoginReply().Field(hotline.FieldCapabilities))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		r, err := c.SearchFiles(ctx, hotline.FileSearch{Query: []byte(".bin"), Path: hotline.FilePath{"Sizes"}})
		require.NoError(t, err)
		require.False(t, r.Incomplete)
		expected := map[string]uint64{"small.bin": 7, "limit.bin": math.MaxUint32}
		if large {
			expected["large.bin"] = 1 << 32
			expected["forked.bin"] = 1<<32 + 1
		}
		got := map[string]uint64{}
		for _, hit := range r.Hits {
			require.Equal(t, hotline.FilePath{"Sizes"}, hit.Parent)
			require.Equal(t, large, hit.Size64 != nil)
			require.Equal(t, uint32(min(hit.Size(), math.MaxUint32)), hit.Item.Size)
			got[string(hit.Item.Name)] = hit.Size()
		}
		require.Equal(t, expected, got)
		r, err = c.SearchFiles(ctx, hotline.FileSearch{Query: []byte("Sizes")})
		require.NoError(t, err)
		require.Len(t, r.Hits, 1)
		require.Nil(t, r.Hits[0].Size64)
		require.Equal(t, uint64(len(expected)), r.Hits[0].Size())
		require.NoError(t, c.Close())
	}
}

func TestFileSearchMatchingAndPaths(t *testing.T) {
	s := startE2EServerWith(t, func(cfg *Config) { cfg.Encoding = "utf8" })
	root := filepath.Join(s.cfgDir, "Files")
	for _, name := range []string{"Straße.txt", "İstanbul.txt", "Café.txt", "a b c.txt"} {
		require.NoError(t, s.srv.FS.WriteFile(filepath.Join(root, name), nil, 0644))
	}
	c := searchClient(t, s)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for query, count := range map[string]int{"STRASSE": 1, "istanbul": 0, "i\u0307stanbul": 1, "CAFE\u0301": 1, " b ": 1, " Straße ": 0} {
		r, err := c.SearchFiles(ctx, hotline.FileSearch{Query: []byte(query)})
		require.NoError(t, err)
		require.Len(t, r.Hits, count, query)
	}
	q := hotline.NewField(hotline.FieldFileName, []byte("strasse"))
	path := func(b []byte) hotline.Field { return hotline.NewField(hotline.FieldFilePath, b) }
	reply, err := c.Do(ctx, hotline.NewTransaction(hotline.TranSearchFiles, q, path([]byte{0, 0})))
	require.NoError(t, err)
	require.Len(t, reply.Fields, 2)
	require.Equal(t, hotline.FieldFileSearchResult, reply.Fields[1].Type)
	require.Nil(t, reply.Field(hotline.FieldData).Data)
	for _, fields := range [][]hotline.Field{
		{q, path(nil)}, {q, path([]byte{0, 0, 0})}, {q, q},
		{q, path([]byte{0, 1, 0, 0, 1, 0xff})},
		{hotline.NewField(hotline.FieldFileName, []byte("\u00a0"))},
		{hotline.NewField(hotline.FieldFileName, []byte{0xff})},
	} {
		errReply, err := c.Do(ctx, hotline.NewTransaction(hotline.TranSearchFiles, fields...))
		require.ErrorContains(t, err, searchBadQuery)
		_, err = hotline.ParseFileSearchResults(errReply)
		requireSearchCode(t, err, hotline.SearchInvalidRequest)
		require.Len(t, errReply.Fields, 2)
	}
}

func TestFileSearchBodyLimit(t *testing.T) {
	s := startE2EServer(t)
	dir := filepath.Join(s.cfgDir, "Files", strings.Repeat("p", 190))
	require.NoError(t, os.MkdirAll(dir, 0755))
	for i := 0; i < searchMaxHits; i++ {
		require.NoError(t, s.srv.FS.WriteFile(filepath.Join(dir, fmt.Sprintf("payload%03d%s", i, strings.Repeat("x", 160))), nil, 0644))
	}
	c := searchClient(t, s)
	req, err := (hotline.FileSearch{Query: []byte("payload")}).Transaction()
	require.NoError(t, err)
	reply, err := c.Do(t.Context(), req)
	require.NoError(t, err)
	b, err := reply.MarshalBinary()
	require.NoError(t, err)
	require.LessOrEqual(t, len(b)-20, searchMaxBody)
	r, err := hotline.ParseFileSearchResults(reply)
	require.NoError(t, err)
	require.True(t, r.Incomplete)
	require.NotEmpty(t, r.Hits)
	require.Less(t, len(r.Hits), searchMaxHits)
}

func TestFileSearchMalformedFrames(t *testing.T) {
	s := startE2EServer(t)
	conn, err := net.Dial("tcp", s.addr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = hotline.NewClient(ctx, conn, hotline.Config{Login: "guest", Capabilities: hotline.CapabilityFileSearch})
	require.NoError(t, err)
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	exchange := func(tx hotline.Transaction, change func([]byte)) *hotline.Transaction {
		t.Helper()
		b, err := tx.MarshalBinary()
		require.NoError(t, err)
		if change != nil {
			change(b)
		}
		_, err = conn.Write(b)
		require.NoError(t, err)
		for {
			reply, err := hotline.ReadTransaction(conn)
			require.NoError(t, err)
			if reply.IsReply && reply.ID == tx.ID {
				return reply
			}
		}
	}
	agreed := hotline.NewTransaction(hotline.TranAgreed, hotline.NewField(hotline.FieldUserName, []byte("Search")), hotline.NewField(hotline.FieldUserIconID, []byte{0, 128}))
	agreed.ID = 12
	require.Zero(t, exchange(agreed, nil).ErrorCode)
	req, err := (hotline.FileSearch{Query: []byte("read")}).Transaction()
	require.NoError(t, err)
	for i, change := range []func([]byte){
		nil, // ID zero
		func(b []byte) { binary.BigEndian.PutUint32(b[8:12], 1) },
		func(b []byte) { binary.BigEndian.PutUint16(b[20:22], 2) }, // missing field
		func(b []byte) { binary.BigEndian.PutUint16(b[24:26], 3) }, // trailing byte
	} {
		req.ID = uint32(i)
		reply := exchange(req, change)
		require.Equal(t, uint32(1), reply.ErrorCode)
		require.Len(t, reply.Fields, 2)
		require.Equal(t, hotline.FieldError, reply.Fields[0].Type)
		require.Equal(t, hotline.NewField(0x0431, []byte{0, 2}), reply.Fields[1])
	}
	req.ID = 42
	require.Zero(t, exchange(req, nil).ErrorCode)
}
