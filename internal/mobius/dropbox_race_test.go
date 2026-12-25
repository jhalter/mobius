package mobius

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
)

// hookedStore runs afterResolve once, just after a path into Pub is first resolved: the moment
// between a Drop Box check and the read or change that it allows.
type hookedStore struct {
	*OSFileStore
	resolved     atomic.Bool
	afterResolve func()
}

func (s *hookedStore) resolvePath(name string) (string, error) {
	target, err := s.OSFileStore.resolvePath(name)
	// Not a sync.Once: the swap resolves such paths too, and must not wait for this call.
	if strings.Contains(name, "Pub") && s.resolved.CompareAndSwap(false, true) {
		s.afterResolve()
	}
	return target, err
}

// aliasSwap is a library in which an operator's alias leads to a Drop Box, and a client who may
// move folders, but not view Drop Boxes, has made a folder of the alias's name.
//
//	Files/Drop Box/secret.txt   "secret"
//	Files/Aliases/Inbox         alias to Files/Drop Box
//	Files/Pub/Inbox/secret.txt  "decoy"
//	Files/Tmp
type aliasSwap struct {
	root  string
	store *hookedStore
	cc    *ClientConn
	done  chan struct{}
}

func newAliasSwap(t *testing.T) *aliasSwap {
	t.Helper()
	root := filepath.Join(t.TempDir(), "Files")
	for _, dir := range []string{"Drop Box", "Aliases", "Pub/Inbox", "Tmp"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "Drop Box", "secret.txt"), []byte("secret"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "Pub", "Inbox", "secret.txt"), []byte("decoy"), 0644))
	if err := os.Symlink(filepath.Join(root, "Drop Box"), filepath.Join(root, "Aliases", "Inbox")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	a := &aliasSwap{root: root, store: &hookedStore{OSFileStore: &OSFileStore{}}, done: make(chan struct{})}
	account := &Account{Login: "guest"}
	for _, bit := range []hotline.Access{hotline.AccessMoveFile, hotline.AccessMoveFolder, hotline.AccessDownloadFile} {
		account.Access.Set(bit)
	}
	a.cc = &ClientConn{
		Account: account,
		Logger:  NewTestLogger(),
		Server: &Server{
			FS:          a.store,
			Config:      Config{FileRoot: root},
			TextDecoder: encoding.Nop.NewDecoder(),
			TextEncoder: encoding.Nop.NewEncoder(),
		},
	}
	// The swap is started in the gap and given ample time to finish there, if nothing stops it.
	a.store.afterResolve = func() {
		go func() {
			defer close(a.done)
			a.move(t, "Pub", "Inbox", "Tmp")
			a.move(t, "Aliases", "Inbox", "Pub")
		}()
		select {
		case <-a.done:
		case <-time.After(300 * time.Millisecond):
		}
	}
	return a
}

func (a *aliasSwap) move(t *testing.T, from, name, to string) {
	tr := NewTransaction(hotline.TranMoveFile, a.cc.ID,
		hotline.NewField(hotline.FieldFilePath, encodeFilePath(from)),
		hotline.NewField(hotline.FieldFileName, []byte(name)),
		hotline.NewField(hotline.FieldFileNewPath, encodeFilePath(to)))
	reply := HandleMoveFile(a.cc, &tr)
	if reply[0].ErrorCode != 0 {
		panic(fmt.Sprintf("move %s/%s to %s: %s", from, name, to, reply[0].Field(hotline.FieldError).Data))
	}
}

// swapped waits for the swap and checks that it was made, so that the test did what it meant to.
func (a *aliasSwap) swapped(t *testing.T) {
	t.Helper()
	<-a.done
	info, err := os.Lstat(filepath.Join(a.root, "Pub", "Inbox"))
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&fs.ModeSymlink, "the alias took the folder's place")
}

// A path is checked and then read. An alias moved to where a folder was, between the two, would
// make the checked path lead into the alias's target.
func TestDropBoxReadsExcludeAliasSwaps(t *testing.T) {
	for name, read := range map[string]func(FileStore, string) (string, error){
		"open": func(store FileStore, dir string) (string, error) {
			f, err := store.Open(filepath.Join(dir, "secret.txt"))
			if err != nil {
				return "", err
			}
			defer func() { _ = f.Close() }()
			data := make([]byte, 16)
			n, _ := f.Read(data)
			return string(data[:n]), nil
		},
		"read file": func(store FileStore, dir string) (string, error) {
			data, err := store.ReadFile(filepath.Join(dir, "secret.txt"))
			return string(data), err
		},
		"list": func(store FileStore, dir string) (string, error) {
			entries, err := store.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				return "", err
			}
			info, err := entries[0].Info()
			if err != nil {
				return "", err
			}
			return map[int64]string{5: "decoy", 6: "secret"}[info.Size()], nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAliasSwap(t)
			store := a.cc.ReadFileStore()
			inbox := filepath.Join(a.root, "Pub", "Inbox")

			got, err := read(store, inbox)
			require.NoError(t, err)
			require.Equal(t, "decoy", got, "the read saw the folder that was checked")

			a.swapped(t)
			_, err = read(store, inbox)
			require.ErrorIs(t, err, ErrDropBoxAccess)
		})
	}
}

// The same swap between the check of a move and the move itself would carry a file out of the
// Drop Box.
func TestDropBoxChangesExcludeAliasSwaps(t *testing.T) {
	a := newAliasSwap(t)
	a.move(t, "Pub/Inbox", "secret.txt", "Tmp")

	a.swapped(t)
	data, err := os.ReadFile(filepath.Join(a.root, "Drop Box", "secret.txt"))
	require.NoError(t, err)
	require.Equal(t, "secret", string(data), "the file is still in the Drop Box")
	data, err = os.ReadFile(filepath.Join(a.root, "Tmp", "secret.txt"))
	require.NoError(t, err)
	require.Equal(t, "decoy", string(data), "the checked file was moved")
}

// Whether a name is taken in a Drop Box is not shown through an alias either.
func TestDropBoxAliasHidesMissingItems(t *testing.T) {
	a := newAliasSwap(t)
	a.store.afterResolve = func() {} // nothing moves in this test
	store := a.cc.ReadFileStore()
	alias := filepath.Join(a.root, "Aliases", "Inbox")
	for _, name := range []string{"secret.txt", "missing.txt"} {
		_, err := store.Stat(filepath.Join(alias, name))
		require.ErrorIs(t, err, ErrDropBoxAccess, name)
		_, err = NewFile(store, filepath.Join(alias, name), 0)
		require.ErrorIs(t, err, ErrDropBoxAccess, name)
	}
	_, err := store.Stat(filepath.Join(a.root, "Pub", "missing.txt"))
	require.ErrorIs(t, err, fs.ErrNotExist)
}

// The restricted walk must visit what filepath.Walk visits, in its order, where there is no Drop
// Box: folder downloads depend on it.
func TestDropBoxWalkMatchesFilepathWalk(t *testing.T) {
	root := t.TempDir()
	for _, file := range []string{"b/2", "b/c/3", "a", "b.txt", "empty/.keep", ".hidden/x"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(file)), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte(file), 0644))
	}
	if err := os.Symlink(filepath.Join(root, "b"), filepath.Join(root, "b-alias")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join(root, "gone"), filepath.Join(root, "dangling")))
	root, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)

	type visit struct {
		path string
		mode fs.FileMode
		size int64
	}
	walk := func(walker func(string, filepath.WalkFunc) error, start, skip string) (visits []visit) {
		require.NoError(t, walker(start, func(path string, info fs.FileInfo, err error) error {
			require.NoError(t, err)
			size := info.Size()
			if info.IsDir() {
				size = 0 // not the same on every filesystem
			}
			visits = append(visits, visit{path, info.Mode(), size})
			if skip != "" && strings.HasSuffix(path, skip) {
				return filepath.SkipDir
			}
			return nil
		}))
		return visits
	}

	cc := &ClientConn{Account: &Account{}, Server: &Server{FS: &OSFileStore{}, Config: Config{FileRoot: root}}}
	store := cc.ReadFileStore()
	for _, tc := range []struct{ name, start, skip string }{
		{"whole tree", root, ""},
		{"a file", filepath.Join(root, "a"), ""},
		{"skip a folder", root, "c"},
		{"skip the rest of a folder", root, "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := walk(filepath.Walk, tc.start, tc.skip)
			require.NotEmpty(t, want)
			require.Equal(t, want, walk(store.Walk, tc.start, tc.skip))
		})
	}
}

// shortNameStore is a filesystem that also knows a folder by a short name, as Windows does.
type shortNameStore struct{ *OSFileStore }

func (shortNameStore) long(name string) string {
	return strings.ReplaceAll(name, "DROPBO~1", "Team Drop Box")
}
func (s shortNameStore) resolvePath(name string) (string, error) {
	return s.OSFileStore.resolvePath(s.long(name))
}
func (s shortNameStore) Stat(name string) (fs.FileInfo, error) {
	return s.OSFileStore.Stat(s.long(name))
}
func (s shortNameStore) ReadLink(name string) (string, error) {
	return s.OSFileStore.ReadLink(s.long(name))
}
func (s shortNameStore) Rename(from, to string) error {
	return s.OSFileStore.Rename(s.long(from), s.long(to))
}
func (s shortNameStore) RemoveAll(name string) error { return s.OSFileStore.RemoveAll(s.long(name)) }
func (s shortNameStore) Symlink(from, to string) error {
	return s.OSFileStore.Symlink(s.long(from), s.long(to))
}

// A Drop Box must not be changed under another name that the filesystem has for it.
func TestDropBoxChangesSeeTheStoredName(t *testing.T) {
	short := hotline.NewField(hotline.FieldFileName, []byte("DROPBO~1"))
	for _, tc := range []struct {
		name    string
		handler HandlerFunc
		kind    hotline.TranType
		field   hotline.Field
	}{
		{"rename", HandleSetFileInfo, hotline.TranSetFileInfo, hotline.NewField(hotline.FieldFileNewName, []byte("Open"))},
		{"move", HandleMoveFile, hotline.TranMoveFile, hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("Pub"))},
		{"delete", HandleDeleteFile, hotline.TranDeleteFile, hotline.Field{}},
		{"alias", HandleMakeAlias, hotline.TranMakeFileAlias, hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("Pub"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "Files")
			box := filepath.Join(root, "Team Drop Box")
			require.NoError(t, os.MkdirAll(box, 0755))
			require.NoError(t, os.Mkdir(filepath.Join(root, "Pub"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(box, "secret.txt"), []byte("secret"), 0644))

			cc := dropBoxManager(t)
			cc.Server.FS = shortNameStore{&OSFileStore{}}
			cc.Server.Config.FileRoot = root
			tr := NewTransaction(tc.kind, cc.ID, short, tc.field)
			reply := tc.handler(cc, &tr)
			require.NotZero(t, reply[0].ErrorCode)

			require.FileExists(t, filepath.Join(box, "secret.txt"))
			entries, err := os.ReadDir(filepath.Join(root, "Pub"))
			require.NoError(t, err)
			require.Empty(t, entries)

			cc.Account.Access.Set(hotline.AccessViewDropBoxes)
			require.Zero(t, tc.handler(cc, &tr)[0].ErrorCode)
		})
	}
}
