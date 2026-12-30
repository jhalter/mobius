package mobius

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/require"
)

// Force page boundaries between data and resource forks. The object size
// override exercises large uploads without allocating their data.
type searchBucket struct {
	*fakeS3
	lists, heads, gets atomic.Int32
}

func (a *searchBucket) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	a.lists.Add(1)
	if in.Delimiter != nil || aws.ToString(in.Prefix) != "site/Files/" {
		return nil, errors.New("unexpected search prefix or delimiter")
	}
	out, err := a.fakeS3.ListObjectsV2(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	start := 0
	if in.ContinuationToken != nil {
		start, err = strconv.Atoi(*in.ContinuationToken)
		if err != nil {
			return nil, err
		}
	}
	end := min(start+2, len(out.Contents))
	if end < len(out.Contents) {
		out.IsTruncated = aws.Bool(true)
		out.NextContinuationToken = aws.String(strconv.Itoa(end))
	}
	out.Contents = out.Contents[start:end]
	for i, o := range out.Contents {
		if strings.HasSuffix(*o.Key, "/Big.bin") {
			*out.Contents[i].Size = math.MaxUint32
		}
	}
	return out, nil
}

func (a *searchBucket) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	a.heads.Add(1)
	return a.fakeS3.HeadObject(ctx, in, opts...)
}

func (a *searchBucket) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	a.gets.Add(1)
	if !strings.Contains(*in.Key, "/.info_") {
		return nil, errors.New("unexpected data read")
	}
	return a.fakeS3.GetObject(ctx, in, opts...)
}

func TestFileSearchR2Session(t *testing.T) {
	f := &searchBucket{fakeS3: newFakeS3()}
	store := newR2FileStore(f, f, "bucket", "site", t.TempDir())
	for _, name := range []string{"Docs/ReadMe.txt", "Docs/.rsrc_ReadMe.txt", "Docs/.rsrc_Big.bin", "Docs/Big.bin", "Docs/ReadMe.incomplete", "Drop Box/ReadMe", "Ignore/ReadMe", "Empty/", "Bad/../ReadMe", "Bad//ReadMe", strings.Repeat("x", 256) + "/ReadMe"} {
		f.put("site/Files/"+name, []byte("x"))
	}
	f.put("site/Files2/ReadMe", nil)
	f.put("other/Files/ReadMe", nil)
	info := hotline.NewInfoFork("ReadMe.txt", hotline.FileTime{}, hotline.FileType{TypeCode: "TEST", CreatorCode: "MBUS"})
	data, err := info.MarshalBinary()
	require.NoError(t, err)
	f.put("site/Files/Docs/.info_ReadMe.txt", data)
	s := startE2EServerWithStore(t, func(c *Config) { c.FileRoot = "Files"; c.IgnoreFiles = []string{"^Ignore"} }, store)
	require.Eventually(t, func() bool { return f.lists.Load() >= 6 }, 3*time.Second, time.Millisecond)
	c := searchClient(t, s)
	require.Equal(t, hotline.CapabilityFileSearch, c.Capabilities())
	find := func(c *hotline.Client, query string, path ...string) []hotline.FileSearchHit {
		t.Helper()
		results, err := c.SearchFiles(t.Context(), hotline.FileSearch{Query: []byte(query), Path: path})
		require.NoError(t, err)
		require.False(t, results.Incomplete)
		return results.Hits
	}
	require.Empty(t, find(c, "Big"))
	require.Zero(t, f.gets.Load())
	for range 2 {
		hits := find(c, "readME")
		require.Len(t, hits, 1)
		require.Equal(t, hotline.FilePath{"Docs"}, hits[0].Parent)
		require.Equal(t, uint64(2), hits[0].Size())
		require.Equal(t, hotline.FourCC("TEST"), hits[0].Item.Type)
		require.Equal(t, hotline.FourCC("MBUS"), hits[0].Item.Creator)
	}
	require.Len(t, find(c, "readme", "Docs"), 1)
	require.Len(t, find(c, "empty"), 1)
	require.Zero(t, find(c, "Drop Box")[0].Size())
	for _, dir := range []string{"Drop Box", "Ignore", "Bad"} {
		_, err := c.SearchFiles(t.Context(), hotline.FileSearch{Query: []byte("readme"), Path: hotline.FilePath{dir}})
		requireSearchCode(t, err, hotline.SearchFolderUnavailable)
	}
	large := searchClientWith(t, s, hotline.CapabilityFileSearch|hotline.LargeFiles)
	require.Equal(t, uint64(math.MaxUint32+1), find(large, "Big")[0].Size())
	require.Equal(t, uint64(1), find(c, "Docs")[0].Size())
	require.Equal(t, uint64(2), find(large, "Docs")[0].Size())
	cfg := s.srv.Config
	cfg.IgnoreFiles = []string{"^Docs", "^Ignore"}
	s.srv.ApplyLiveConfig(&cfg)
	require.Empty(t, find(c, "readme"))
	require.EqualValues(t, 6, f.lists.Load())
	require.EqualValues(t, 1, f.gets.Load())
	require.Zero(t, f.heads.Load())
}

type indexListCounter struct {
	*fakeS3
	lists, heads atomic.Int32
}

func (c *indexListCounter) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	c.lists.Add(1)
	return c.fakeS3.ListObjectsV2(ctx, in, opts...)
}

func (c *indexListCounter) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	c.heads.Add(1)
	return c.fakeS3.HeadObject(ctx, in, opts...)
}

func TestFileSearchIndexRefreshInterval(t *testing.T) {
	for _, interval := range []time.Duration{0, 10 * time.Minute} {
		t.Run(interval.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeS3()
				counter := &indexListCounter{fakeS3: f}
				store := newR2FileStore(counter, f, "bucket", "site", t.TempDir())
				cfg := Config{FileRoot: "Files", EnableFileSearch: true, FileSearchIndexRefreshInterval: RefreshInterval(interval)}
				s, err := NewServer(WithConfig(cfg), WithFileStore(store))
				require.NoError(t, err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				s.filenames.start(ctx)
				synctest.Wait()
				require.Equal(t, 1, int(counter.lists.Load()), "startup builds the default root")
				check := func(root string, count int) {
					t.Helper()
					b, err := s.filenames.load(ctx, root, false)
					require.NoError(t, err)
					require.Len(t, b.tree.items, count)
				}
				check("Private", 0)
				f.put("site/Files/external", nil)
				f.put("site/Private/external", nil)
				time.Sleep(6 * time.Minute)
				synctest.Wait()
				check("Files", 0)
				check("Private", 0)
				require.Equal(t, 2, int(counter.lists.Load()))
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if interval == 0 {
					check("Files", 0)
					check("Private", 0)
					require.Equal(t, 2, int(counter.lists.Load()))
				} else {
					require.Equal(t, 3, int(counter.lists.Load()), "only the default root refreshes in the background")
					check("Files", 1)
					check("Private", 1)
					require.Equal(t, 4, int(counter.lists.Load()))
				}
				require.NoError(t, store.WriteFile("Files/upload", nil, 0644))
				if interval == 0 {
					check("Files", 1)
					check("Private", 0)
					require.EqualValues(t, 2, counter.lists.Load())
				} else {
					check("Files", 2)
					check("Private", 1)
					require.EqualValues(t, 4, counter.lists.Load())
				}
			})
		})
	}
}

func TestFileSearchIndexChanges(t *testing.T) {
	for _, backend := range []string{"os", "r2"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			var store FileStore = NewOSFileStore(root)
			f := newFakeS3()
			if backend == "r2" {
				root = "Files"
				store = newR2FileStore(f, f, "bucket", "site", t.TempDir())
			}
			s, err := NewServer(WithConfig(Config{FileRoot: root, EnableFileSearch: true}), WithFileStore(store))
			require.NoError(t, err)
			cc := &ClientConn{Server: s, Account: &Account{}}
			find := func(query string, count int) []hotline.FileSearchHit {
				t.Helper()
				tx := cc.runFileSearch(t.Context(), &Transaction{}, nil, query)
				require.Zero(t, tx.ErrorCode)
				wire := tx.wire()
				result, err := hotline.ParseFileSearchResults(&wire)
				require.NoError(t, err)
				require.Len(t, result.Hits, count)
				return result.Hits
			}
			find("name", 0)
			dir := filepath.Join(root, "Folder")
			require.NoError(t, store.Mkdir(dir, 0755))
			find("Folder", 1)
			name := filepath.Join(dir, "name")
			require.NoError(t, store.WriteFile(name+".incomplete", []byte("hello"), 0644))
			find("name", 0)
			require.NoError(t, store.Rename(name+".incomplete", name))
			require.Equal(t, uint64(5), find("name", 1)[0].Size())
			w, err := store.Create(name)
			require.NoError(t, err)
			_, err = w.Write([]byte("updated"))
			require.NoError(t, err)
			require.NoError(t, w.Close())
			require.Equal(t, uint64(7), find("name", 1)[0].Size())
			renamed := filepath.Join(dir, "after")
			require.NoError(t, store.Rename(name, renamed))
			find("name", 0)
			find("after", 1)
			require.NoError(t, store.Remove(renamed))
			find("after", 0)
			require.NoError(t, store.RemoveAll(dir))
			find("Folder", 0)
			if backend == "os" {
				require.NoError(t, os.WriteFile(filepath.Join(root, "external"), nil, 0644))
			} else {
				f.put("site/Files/external", nil)
			}
			find("external", 0)
			_, err = s.filenames.load(t.Context(), root, true)
			require.NoError(t, err)
			find("external", 1)
		})
	}
}

func TestFileSearchR2FailedRefreshAndAccountRoots(t *testing.T) {
	f := &indexListCounter{fakeS3: newFakeS3()}
	store := newR2FileStore(f, f, "bucket", "site", t.TempDir())
	s, err := NewServer(WithConfig(Config{FileRoot: "Files", EnableFileSearch: true}), WithFileStore(store))
	require.NoError(t, err)
	for i := range indexMaxRoots + 1 {
		root := fmt.Sprintf("private%d", i)
		f.put("site/"+root+"/hello", nil)
		b, err := s.filenames.load(t.Context(), root, false)
		require.NoError(t, err)
		require.Len(t, b.tree.items, 1)
	}
	require.Len(t, s.filenames.roots, indexMaxRoots)
	require.NotContains(t, s.filenames.roots, "private0")
	f.put("site/Files/public", nil)
	cc := &ClientConn{Server: s, Account: &Account{FileRoot: "private1"}}
	reply := cc.runFileSearch(t.Context(), &Transaction{}, nil, "public")
	require.Zero(t, reply.ErrorCode)
	require.Len(t, reply.Fields, 1)
	require.NoError(t, store.WriteFile("private1/second", nil, 0644))
	lists := f.lists.Load()
	// Simulate a completed upload whose size was unavailable.
	store.changed("private1/second", indexWrite)
	f.failOp["HeadObject"] = errors.New("offline")
	requireSearchFailure(t, cc.runFileSearch(t.Context(), &Transaction{}, nil, "hello"), hotline.SearchFailed)
	reply = cc.runFileSearch(t.Context(), &Transaction{}, nil, "second")
	require.Zero(t, reply.ErrorCode)
	require.Len(t, reply.Fields, 2)
	require.Equal(t, lists, f.lists.Load(), "metadata retry should not list the root")
	f.failOp["ListObjectsV2"] = errors.New("offline")
	_, err = s.filenames.load(t.Context(), "private1", true)
	require.ErrorContains(t, err, "offline")
	reply = cc.runFileSearch(t.Context(), &Transaction{}, nil, "second")
	require.Zero(t, reply.ErrorCode)
	require.Len(t, reply.Fields, 2)
}

// Hold a page after its contents have been captured so the test can mutate
// the store, attach another reader, or cancel the server during a listing.
type blockingSearchBucket struct {
	*fakeS3
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (f *blockingSearchBucket) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	out, err := f.fakeS3.ListObjectsV2(ctx, in, opts...)
	if f.calls.Add(1) == 1 {
		close(f.started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.release:
		}
	}
	return out, err
}

func TestFileSearchIndexInFlight(t *testing.T) {
	for _, scenario := range []string{"readers", "mutation", "shutdown"} {
		t.Run(scenario, func(t *testing.T) {
			f := &blockingSearchBucket{fakeS3: newFakeS3(), started: make(chan struct{}), release: make(chan struct{})}
			store := newR2FileStore(f, f, "bucket", "site", t.TempDir())
			s, err := NewServer(WithConfig(Config{FileRoot: "Files", EnableFileSearch: true}), WithFileStore(store))
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s.filenames.start(ctx)
			select {
			case <-f.started:
			case <-time.After(2 * time.Second):
				t.Fatal("startup did not list bucket")
			}
			if scenario != "shutdown" {
				wait, stop := context.WithTimeout(t.Context(), 10*time.Millisecond)
				defer stop()
				_, err = s.filenames.load(wait, "Files", false)
				require.ErrorIs(t, err, errIndexBusy)
				if scenario == "mutation" {
					require.NoError(t, store.WriteFile("Files/new", nil, 0644))
				}
				close(f.release)
				b, err := s.filenames.load(t.Context(), "Files", false)
				require.NoError(t, err)
				if scenario == "mutation" {
					require.Len(t, b.tree.items, 1)
				} else {
					require.Empty(t, b.tree.items)
				}
				require.EqualValues(t, 1, f.calls.Load())
			}
			cancel()
			done := make(chan struct{})
			go func() { s.connWG.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("listing blocked shutdown")
			}
		})
	}
}

func TestFileSearchTruncatedIndex(t *testing.T) {
	for _, backend := range []string{"os", "r2"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			var store FileStore = NewOSFileStore(root)
			if backend == "r2" {
				root = "Files"
				f := newFakeS3()
				store = newR2FileStore(f, f, "bucket", "site", t.TempDir())
			}
			s, err := NewServer(WithConfig(Config{FileRoot: root, EnableFileSearch: true}), WithFileStore(store))
			require.NoError(t, err)
			require.NoError(t, store.WriteFile(filepath.Join(root, ".rsrc_big"), []byte("fork"), 0644))
			b := indexBuilder{server: s, nodes: 1}
			_, err = b.add(&b.tree, "big", false, math.MaxUint32, nil)
			require.NoError(t, err)
			_, err = b.add(&b.tree, ".rsrc_big", false, 4, nil)
			require.ErrorIs(t, err, errSearchLimit)
			b.tree.finish(true)
			ready := make(chan struct{})
			close(ready)
			s.filenames.roots[root] = &indexBuild{tree: &b.tree, ready: ready, started: time.Now(), incomplete: true}
			for _, large := range []bool{false, true} {
				cc := &ClientConn{Server: s, Account: &Account{}, largeFiles: large}
				tx := cc.runFileSearch(t.Context(), &Transaction{}, nil, "big")
				require.Zero(t, tx.ErrorCode)
				wire := tx.wire()
				caps := hotline.CapabilityFileSearch
				if large {
					caps |= hotline.LargeFiles
				}
				r, err := hotline.ParseFileSearchResultsWithCapabilities(&wire, caps)
				require.NoError(t, err)
				require.True(t, r.Incomplete)
				if large {
					require.Len(t, r.Hits, 1)
					require.Equal(t, uint64(math.MaxUint32+4), r.Hits[0].Size())
				} else {
					require.Empty(t, r.Hits)
				}
			}
		})
	}
}

func TestFileSearchIndexUploadTouchesOnlyChangedPaths(t *testing.T) {
	for _, backend := range []string{"os", "r2"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			var store FileStore = NewOSFileStore(root)
			api := &indexListCounter{fakeS3: newFakeS3()}
			if backend == "r2" {
				root = "Files"
				store = newR2FileStore(api, api, "bucket", "site", t.TempDir())
			}
			docs, other := filepath.Join(root, "Docs"), filepath.Join(root, "Other")
			for _, dir := range []string{docs, other} {
				require.NoError(t, store.Mkdir(dir, 0755))
				require.NoError(t, store.WriteFile(filepath.Join(dir, "old"), nil, 0644))
			}
			s, err := NewServer(WithConfig(Config{FileRoot: root, EnableFileSearch: true}), WithFileStore(store))
			require.NoError(t, err)
			load := func(path string) *indexBuild {
				t.Helper()
				b, err := s.filenames.load(t.Context(), path, false)
				require.NoError(t, err)
				return b
			}
			before, private, untouched := load(root), load(docs), load(other)
			lists, heads := api.lists.Load(), api.heads.Load()
			// An external change under a sibling would be picked up by an
			// accidental rescan, even if the resulting tree looked identical.
			if backend == "os" {
				require.NoError(t, os.WriteFile(filepath.Join(other, "external"), nil, 0644))
			} else {
				api.put("site/Files/Other/external", nil)
			}
			path := filepath.Join(docs, "new")
			require.NoError(t, store.WriteFile(path+".incomplete", []byte("data"), 0644))
			require.Same(t, before, load(root))
			require.NoError(t, store.WriteFile(filepath.Join(docs, ".rsrc_new"), []byte("fork"), 0644))
			info := hotline.NewInfoFork("new", hotline.FileTime{}, hotline.FileType{TypeCode: "TEST", CreatorCode: "MBUS"})
			data, err := info.MarshalBinary()
			require.NoError(t, err)
			require.NoError(t, store.WriteFile(filepath.Join(docs, ".info_new"), data, 0644))
			require.NoError(t, store.Rename(path+".incomplete", path))
			after := load(root)
			require.Len(t, after.tree.items, 2)
			require.Same(t, before.tree.items[1], after.tree.items[1])
			require.Same(t, untouched, load(other))
			require.Len(t, before.tree.items[0].folder.items, 1)
			files := after.tree.items[0].folder.items
			require.Len(t, files, 2)
			require.Equal(t, "new", files[0].name)
			require.EqualValues(t, 8, files[0].size)
			require.Equal(t, hotline.FourCC("TEST"), files[0].fileType(t.Context(), store, docs).TypeCode)
			require.Same(t, before.tree.items[0].folder.items[0], files[1])
			if backend == "r2" {
				require.Equal(t, heads, api.heads.Load())
			}
			require.Same(t, after, load(root))
			require.Len(t, load(docs).tree.items, 2)
			require.Len(t, private.tree.items, 1)
			require.Equal(t, lists, api.lists.Load(), "upload should not list any prefix")
			require.NoError(t, store.Remove(filepath.Join(docs, ".rsrc_new")))
			require.EqualValues(t, 4, load(docs).tree.items[0].size)
			require.NoError(t, store.Remove(filepath.Join(docs, ".info_new")))
			require.Nil(t, load(docs).tree.items[0].info)
			require.NoError(t, store.Rename(path, filepath.Join(other, "moved")))
			beforeMoveSearch := api.heads.Load()
			moved := load(root)
			require.Equal(t, beforeMoveSearch, api.heads.Load())
			require.Len(t, moved.tree.items[0].folder.items, 1)
			require.Len(t, moved.tree.items[1].folder.items, 2)
			require.Equal(t, "moved", moved.tree.items[1].folder.items[0].name)
			require.Equal(t, lists, api.lists.Load(), "file move should not list any prefix")
			// Directory moves may scan the destination subtree. Recheck
			// the Drop Box rules using the new parent name.
			require.NoError(t, store.Rename(other, filepath.Join(root, "Drop Box")))
			renamed := load(root)
			require.Same(t, moved.tree.items[0], renamed.tree.items[0])
			require.True(t, renamed.tree.items[1].dropBox)
			cc := &ClientConn{Server: s, Account: &Account{}}
			reply := cc.runFileSearch(t.Context(), &Transaction{}, nil, "moved")
			require.Zero(t, reply.ErrorCode)
			require.Len(t, reply.Fields, 1)
			require.NoError(t, store.RemoveAll(filepath.Join(root, "Drop Box")))
			require.Len(t, load(root).tree.items, 1)
		})
	}
}

func TestFileSearchR2BatchMetadata(t *testing.T) {
	f := &indexListCounter{fakeS3: newFakeS3()}
	store := newR2FileStore(f, f, "bucket", "site", t.TempDir())
	s, err := NewServer(WithConfig(Config{FileRoot: "Files", EnableFileSearch: true}), WithFileStore(store))
	require.NoError(t, err)
	cc := &ClientConn{Server: s, Account: &Account{}}
	search := func(query string) []hotline.FileSearchHit {
		t.Helper()
		reply := cc.runFileSearch(t.Context(), &Transaction{}, nil, query)
		require.Zero(t, reply.ErrorCode)
		tx := reply.wire()
		r, err := hotline.ParseFileSearchResults(&tx)
		require.NoError(t, err)
		require.False(t, r.Incomplete)
		return r.Hits
	}
	require.Empty(t, search("upload"))
	for i := range 100 {
		path := fmt.Sprintf("Files/upload%03d", i)
		data := make([]byte, i)
		switch i % 3 {
		case 0:
			require.NoError(t, store.WriteFile(path, data, 0644))
		case 1:
			w, err := store.Create(path)
			require.NoError(t, err)
			_, err = w.Write(data[:i/2])
			require.NoError(t, err)
			_, err = w.Write(data[i/2:])
			require.NoError(t, err)
			require.NoError(t, w.Close())
		case 2:
			staged := path + IncompleteFileSuffix
			require.NoError(t, store.WriteFile(staged, data[:i/2], 0644))
			w, err := store.OpenFile(staged, os.O_WRONLY|os.O_APPEND, 0644)
			require.NoError(t, err)
			_, err = w.Write(data[i/2:])
			require.NoError(t, err)
			require.NoError(t, w.Close())
			require.NoError(t, store.Rename(staged, path))
		}
	}
	for range 2 {
		hits := search("upload")
		require.Len(t, hits, 100)
		for i, h := range hits {
			require.Equal(t, uint64(i), h.Size())
		}
	}
	require.EqualValues(t, 1, f.lists.Load(), "only the initial listing")
	require.Zero(t, f.heads.Load(), "no readback after 100 uploads")
}

func TestFileSearchR2IndependentForks(t *testing.T) {
	f := &indexListCounter{fakeS3: newFakeS3()}
	store := newR2FileStore(f, f, "bucket", "site", t.TempDir())
	f.put("site/Files/Explicit/", nil)
	f.put("site/Files/Explicit/.rsrc_data", []byte("abc"))
	s, err := NewServer(WithConfig(Config{FileRoot: "Files", EnableFileSearch: true}), WithFileStore(store))
	require.NoError(t, err)
	load := func() []*indexEntry {
		t.Helper()
		b, err := s.filenames.load(t.Context(), "Files", false)
		require.NoError(t, err)
		return b.tree.items
	}
	require.Empty(t, load()[0].folder.items)
	write := func(name, text string) {
		t.Helper()
		require.NoError(t, store.WriteFile("Files/"+name, []byte(text), 0644))
	}
	write("Explicit/data", "one")
	require.EqualValues(t, 6, load()[0].folder.items[0].size)
	write("Explicit/data", "longer")
	require.EqualValues(t, 9, load()[0].folder.items[0].size)
	write("Explicit/.rsrc_data", "x")
	require.EqualValues(t, 7, load()[0].folder.items[0].size)
	write("Implicit/.rsrc_data", "fork")
	require.Empty(t, load()[1].folder.items)
	require.NoError(t, store.Rename("Files/Explicit/data", "Files/Implicit/data"))
	heads := f.heads.Load() // The storage copy operation itself checks the source.
	require.EqualValues(t, 10, load()[1].folder.items[0].size)
	require.NoError(t, store.Remove("Files/Explicit/.rsrc_data"))
	require.NoError(t, store.Remove("Files/Implicit/data"))
	require.Empty(t, load()[1].folder.items)
	require.NoError(t, store.Remove("Files/Implicit/.rsrc_data"))
	items := load()
	require.Len(t, items, 1)
	require.Equal(t, "Explicit", items[0].name)
	require.Empty(t, items[0].folder.items)
	require.Equal(t, heads, f.heads.Load())
	require.EqualValues(t, 1, f.lists.Load())
}

func TestFileSearchIgnoreCacheReload(t *testing.T) {
	f := &indexListCounter{fakeS3: newFakeS3()}
	store := newR2FileStore(f, f, "bucket", "site", t.TempDir())
	f.put("site/Files/Docs/secret", nil)
	f.put("site/Files/Docs/public", nil)
	f.put("site/Files/Drop Box/public", nil)
	cfg := Config{FileRoot: "Files", EnableFileSearch: true, IgnoreFiles: []string{"^secret"}}
	s, err := NewServer(WithConfig(cfg), WithFileStore(store))
	require.NoError(t, err)
	cc := &ClientConn{Server: s, Account: &Account{}}
	search := func(q string) []hotline.FileSearchHit {
		t.Helper()
		tx := cc.runFileSearch(t.Context(), &Transaction{}, nil, q)
		require.Zero(t, tx.ErrorCode)
		wire := tx.wire()
		r, err := hotline.ParseFileSearchResults(&wire)
		require.NoError(t, err)
		return r.Hits
	}
	build, err := s.filenames.load(t.Context(), "Files", false)
	require.NoError(t, err)
	secret := build.tree.items[0].folder.items[1]
	first := s.liveConfig().searchFilter
	require.Same(t, first.hide, secret.ignore.Load())
	require.Empty(t, search("secret"))
	require.Len(t, search("public"), 1)
	require.EqualValues(t, 1, search("Docs")[0].Size())
	s.ApplyLiveConfig(&cfg)
	require.Same(t, first, s.liveConfig().searchFilter, "unrelated reload keeps cached decisions")
	cfg.IgnoreFiles = []string{"^public"}
	s.ApplyLiveConfig(&cfg)
	require.Len(t, search("secret"), 1)
	require.Same(t, s.liveConfig().searchFilter.show, secret.ignore.Load())
	require.Empty(t, search("public"))
	// A reader of an older snapshot must never poison the current rules.
	require.True(t, first.ignored(secret))
	require.Len(t, search("secret"), 1)
	require.NoError(t, store.WriteFile("Files/Docs/public2", nil, 0644))
	require.Empty(t, search("public"))
	cfg.IgnoreFiles = []string{"^Docs$"}
	s.ApplyLiveConfig(&cfg)
	require.Empty(t, search("secret"))
	requireSearchFailure(t, cc.runFileSearch(t.Context(), &Transaction{}, hotline.FilePath{"Docs"}, "secret"), hotline.SearchFolderUnavailable)
	cfg.IgnoreFiles = nil
	s.ApplyLiveConfig(&cfg)
	require.Len(t, search("public"), 2)
	require.EqualValues(t, 3, search("Docs")[0].Size())
	var access hotline.AccessBitmap
	access.Set(hotline.AccessViewDropBoxes)
	cc.SetAccountAccess(access)
	require.Len(t, search("public"), 3)
	require.EqualValues(t, 1, f.lists.Load())
	require.Zero(t, f.heads.Load())
}

func BenchmarkFileSearchWarmIndex(b *testing.B) {
	f := newFakeS3()
	store := newR2FileStore(f, f, "bucket", "", b.TempDir())
	for i := range 100 {
		for j := range 999 {
			f.put(fmt.Sprintf("Files/Dir%03d/Archive-%03d-%03d.txt", i, i, j), nil)
		}
	}
	cfg := Config{FileRoot: "Files", EnableFileSearch: true, IgnoreFiles: []string{"^\\.", "^@"}}
	s, err := NewServer(WithConfig(cfg), WithFileStore(store))
	require.NoError(b, err)
	cc := &ClientConn{Server: s, Account: &Account{}}
	tree, err := s.filenames.load(b.Context(), "Files", false)
	require.NoError(b, err)
	require.False(b, tree.incomplete)
	require.Equal(b, 100000, tree.tree.nodes)
	for _, tc := range []struct {
		name, query string
		scope       hotline.FilePath
		want        int
	}{
		{"miss", "absent", nil, 0},
		{"late", "099-998", nil, 1},
		{"common", "archive", nil, 200},
		{"scopedMiss", "absent", hotline.FilePath{"Dir099"}, 0},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				tx := cc.runFileSearch(b.Context(), &Transaction{}, tc.scope, tc.query)
				if tx.ErrorCode != 0 || len(tx.Fields) != tc.want+1 {
					b.Fatalf("error %d, fields %d", tx.ErrorCode, len(tx.Fields))
				}
			}
		})
	}
}
