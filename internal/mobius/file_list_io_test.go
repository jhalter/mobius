package mobius

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
)

// countingStore counts what is asked of a store.
type countingStore struct {
	FileStore
	stats, readDirs, namesRead, readFiles atomic.Int64
}

func (c *countingStore) readNames(name string) ([]string, error) {
	c.namesRead.Add(1)
	return itemNames(c.FileStore, name)
}

func (c *countingStore) Stat(name string) (fs.FileInfo, error) {
	c.stats.Add(1)
	return c.FileStore.Stat(name)
}

func (c *countingStore) ReadDir(name string) ([]fs.DirEntry, error) {
	c.readDirs.Add(1)
	return c.FileStore.ReadDir(name)
}

func (c *countingStore) ReadFile(name string) ([]byte, error) {
	c.readFiles.Add(1)
	return c.FileStore.ReadFile(name)
}

func listItems(t *testing.T, store FileStore, dir string) map[string]hotline.FileNameWithInfo {
	t.Helper()
	fields, err := readFileNameList(store, dir, []string{`^\.`}, encoding.Nop.NewEncoder(), NewTestLogger())
	require.NoError(t, err)
	items := map[string]hotline.FileNameWithInfo{}
	for _, field := range fields {
		var item hotline.FileNameWithInfo
		require.NoError(t, item.UnmarshalBinary(field.Data))
		items[string(item.Name)] = item
	}
	return items
}

// Clients crawl whole libraries, so a file list must not ask the store about each file what the
// folder's own list has told it. The store is asked once for the folder, once for the children in
// each folder in it, which are counted, and for the stored information of a file that has some.
func TestFileListAsksTheStoreOnlyWhatItsFolderDoesNotTell(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Folder")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "Sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Sub", "inner.txt"), nil, 0o644))
	for i := range 50 {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("plain %02d.txt", i)), []byte("12345"), 0o644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "forked.sit"), []byte("123"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf(RsrcForkNameTemplate, "forked.sit")), []byte("1234567"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "partial.zip"+IncompleteFileSuffix), []byte("12"), 0o644))

	store := &countingStore{FileStore: NewOSFileStore(root)}
	items := listItems(t, store, dir)
	require.Len(t, items, 53)
	assert.Equal(t, uint32(5), items["plain 07.txt"].Size)
	assert.Equal(t, "TEXT", string(items["plain 07.txt"].Type))
	assert.Equal(t, uint32(10), items["forked.sit"].Size, "the data and resource forks")
	assert.Equal(t, uint32(2), items["partial.zip"].Size)
	assert.Equal(t, "HTft", string(items["partial.zip"].Type))
	assert.Equal(t, uint32(1), items["Sub"].Size)

	assert.Zero(t, store.stats.Load(), "nothing is asked about a file")
	assert.Equal(t, int64(2), store.readDirs.Load(), "classic counts check the sizes in the subfolder")
	assert.Zero(t, store.namesRead.Load())
	_, err := listFolder(true, store, dir, []string{`^\.`}, encoding.Nop.NewEncoder(), NewTestLogger())
	require.NoError(t, err)
	assert.Equal(t, int64(3), store.readDirs.Load(), "a large-file session lists just the folder")
	assert.Equal(t, int64(1), store.namesRead.Load(), "only the names in its subfolder")
	assert.Zero(t, store.readFiles.Load())

	// Stored information is read, and only where there is some.
	info := hotline.NewInfoFork("forked.sit", hotline.NewFileTime(time.Now()), hotline.FileType{TypeCode: "SITD", CreatorCode: "SIT!"})
	info.Comment = []byte("a comment")
	data, err := info.MarshalBinary()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf(InfoForkNameTemplate, "forked.sit")), data, 0o644))
	items = listItems(t, store, dir)
	assert.Equal(t, "SITD", string(items["forked.sit"].Type))
	assert.Equal(t, int64(1), store.readFiles.Load())
	assert.Zero(t, store.stats.Load())
}

// A file's resource fork may be stored under another spelling of the file's name than the folder
// lists, which finds it on a filesystem that ignores the difference. The list then asks the
// store, as it would of any name that it cannot rule out.
func TestFileListFindsAForkUnderAnotherSpelling(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "README.txt"), []byte("123"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf(RsrcForkNameTemplate, "readme.txt")), []byte("1234567"), 0o644))
	want := uint32(3)
	if _, err := os.Stat(filepath.Join(root, fmt.Sprintf(RsrcForkNameTemplate, "README.txt"))); err == nil {
		want = 10 // the filesystem takes the two names for one
	}
	assert.Equal(t, want, listItems(t, NewOSFileStore(root), root)["README.txt"].Size)
}
