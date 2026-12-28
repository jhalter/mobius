package mobius

import (
	"bytes"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// library is a file root with a folder beside it that is not part of it.
type library struct {
	base, root, outside string
}

func newLibrary(t *testing.T) library {
	t.Helper()
	base := t.TempDir()
	l := library{base: base, root: filepath.Join(base, "Files"), outside: filepath.Join(base, "outside")}
	require.NoError(t, os.MkdirAll(filepath.Join(l.root, "sub"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(l.outside, "deep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(l.root, "in.txt"), []byte("IN"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(l.outside, "secret.txt"), []byte("CANARY"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(l.outside, "deep", "secret.txt"), []byte("CANARY"), 0o644))
	return l
}

// storeOps is every way to read or change something through a store, each on the path that it
// is given.
var storeOps = map[string]func(s *OSFileStore, name string) error{
	"stat":     func(s *OSFileStore, name string) error { _, err := s.Stat(name); return err },
	"open":     func(s *OSFileStore, name string) error { return closing(s.Open(name)) },
	"readfile": func(s *OSFileStore, name string) error { _, err := s.ReadFile(name); return err },
	"readdir":  func(s *OSFileStore, name string) error { _, err := s.ReadDir(filepath.Dir(name)); return err },
	"readlink": func(s *OSFileStore, name string) error { _, err := s.ReadLink(name); return err },
	"walk": func(s *OSFileStore, name string) error {
		return s.Walk(name, func(_ string, _ fs.FileInfo, err error) error { return err })
	},
	"create": func(s *OSFileStore, name string) error { return closing(s.Create(name)) },
	"openfile": func(s *OSFileStore, name string) error {
		return closing(s.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0o644))
	},
	"new file": func(s *OSFileStore, name string) error {
		return closing(s.OpenFile(name+".new", os.O_WRONLY|os.O_CREATE, 0o644))
	},
	"writefile": func(s *OSFileStore, name string) error { return s.WriteFile(name, []byte("x"), 0o644) },
	"mkdir":     func(s *OSFileStore, name string) error { return s.Mkdir(name+".dir", 0o755) },
	"remove":    func(s *OSFileStore, name string) error { return s.Remove(name) },
	"removeall": func(s *OSFileStore, name string) error { return s.RemoveAll(name) },
	"rename":    func(s *OSFileStore, name string) error { return s.Rename(name, name+".moved") },
	"symlink":   func(s *OSFileStore, name string) error { return s.Symlink(name, name+".alias") },
}

func closing[T io.Closer](c T, err error) error {
	if err != nil {
		return err
	}
	return c.Close()
}

// The store acts on nothing outside the folders it serves, whatever path it is handed. These are
// paths that no request should get this far with: the store must hold even if one does.
func TestStoreRefusesPathsOutsideItsFolders(t *testing.T) {
	for op, run := range storeOps {
		t.Run(op, func(t *testing.T) {
			l := newLibrary(t)
			for _, name := range []string{
				filepath.Join(l.outside, "secret.txt"),
				l.root + "/../outside/secret.txt",
				l.root + "/sub/../../outside/secret.txt",
				l.root + "x/secret.txt", // a folder whose name only starts like the root's
			} {
				before := snapshot(t, l.base)

				err := run(NewOSFileStore(l.root), name)

				assert.ErrorIs(t, err, ErrOutsideFileRoot, name)
				assert.Equal(t, before, snapshot(t, l.base), name)
			}
		})
	}
}

// A store that was told of no folder serves nothing.
func TestStoreWithoutFoldersServesNothing(t *testing.T) {
	l := newLibrary(t)
	for op, run := range storeOps {
		before := snapshot(t, l.base)

		err := run(&OSFileStore{}, filepath.Join(l.root, "in.txt"))

		assert.ErrorIs(t, err, ErrOutsideFileRoot, op)
		assert.Equal(t, before, snapshot(t, l.base), op)
	}
}

// aliasesOut are aliases in the library that lead out of it, each with the path below the alias
// that names the secret file.
var aliasesOut = map[string]struct {
	make func(t *testing.T, l library)
	path []string
}{
	"folder, absolute": {func(t *testing.T, l library) {
		require.NoError(t, os.Symlink(l.outside, filepath.Join(l.root, "link")))
	}, []string{"link", "secret.txt"}},
	"folder, relative": {func(t *testing.T, l library) {
		require.NoError(t, os.Symlink(filepath.Join("..", "outside"), filepath.Join(l.root, "link")))
	}, []string{"link", "secret.txt"}},
	"folder, from a subfolder": {func(t *testing.T, l library) {
		require.NoError(t, os.Symlink(filepath.Join("..", "..", "outside", "deep"), filepath.Join(l.root, "sub", "link")))
	}, []string{"sub", "link", "secret.txt"}},
	"file": {func(t *testing.T, l library) {
		require.NoError(t, os.Symlink(filepath.Join(l.outside, "secret.txt"), filepath.Join(l.root, "link")))
	}, []string{"link"}},
	"through an alias inside": {func(t *testing.T, l library) {
		require.NoError(t, os.Symlink(l.outside, filepath.Join(l.root, "sub", "far")))
		require.NoError(t, os.Symlink(filepath.Join(l.root, "sub", "far"), filepath.Join(l.root, "link")))
	}, []string{"link", "secret.txt"}},
	"the root's parent": {func(t *testing.T, l library) {
		require.NoError(t, os.Symlink("..", filepath.Join(l.root, "link")))
	}, []string{"link", "outside", "secret.txt"}},
}

// An alias itself can be read, renamed and removed like any item, wherever it leads.
func TestAliasesOutOfTheLibraryCanBeManaged(t *testing.T) {
	l := newLibrary(t)
	link := filepath.Join(l.root, "link")
	require.NoError(t, os.Symlink(l.outside, link))
	store := NewOSFileStore(l.root)
	before := snapshot(t, l.outside)

	target, err := store.ReadLink(link)
	require.NoError(t, err)
	assert.Equal(t, l.outside, target)
	require.NoError(t, store.Rename(link, link+"2"))
	require.NoError(t, store.RemoveAll(link+"2"))

	assert.NoFileExists(t, link+"2")
	assert.Equal(t, before, snapshot(t, l.outside))
}

// An alias on disk is followed wherever it leads, to read and to change what is there.
func TestStoreFollowsAliasesOutOfItsFolders(t *testing.T) {
	for alias, tc := range aliasesOut {
		t.Run(alias, func(t *testing.T) {
			l := newLibrary(t)
			tc.make(t, l)
			name := filepath.Join(append([]string{l.root}, tc.path...)...)
			store := NewOSFileStore(l.root)

			data, err := store.ReadFile(name)
			require.NoError(t, err)
			assert.Equal(t, "CANARY", string(data))
			info, err := store.Stat(name)
			require.NoError(t, err)
			assert.EqualValues(t, 6, info.Size())
			_, err = store.Stat(name + ".missing")
			assert.ErrorIs(t, err, fs.ErrNotExist)

			require.NoError(t, store.WriteFile(name, []byte("changed"), 0o644))
			require.NoError(t, store.Rename(name, name+".moved"))
			moved, err := store.ReadFile(name + ".moved")
			require.NoError(t, err)
			assert.Equal(t, "changed", string(moved))
			if len(tc.path) > 1 {
				require.NoError(t, store.Mkdir(filepath.Join(filepath.Dir(name), "made"), 0o755))
				entries, err := store.ReadDir(filepath.Dir(name))
				require.NoError(t, err)
				var names []string
				for _, entry := range entries {
					names = append(names, entry.Name())
				}
				assert.Contains(t, names, "made")
				assert.Contains(t, names, "secret.txt.moved")
			}
		})
	}
}

// An alias that leads out of the library may lead on from there, and back in.
func TestAliasesAreFollowedOnFromOutside(t *testing.T) {
	l := newLibrary(t)
	linked := filepath.Join(l.base, "linked")
	require.NoError(t, os.Mkdir(linked, 0o755))
	require.NoError(t, os.Symlink(linked, filepath.Join(l.root, "link")))
	require.NoError(t, os.Symlink(l.outside, filepath.Join(linked, "out")))
	require.NoError(t, os.Symlink(filepath.Join(l.root, "in.txt"), filepath.Join(linked, "back")))
	store := NewOSFileStore(l.root)

	data, err := store.ReadFile(filepath.Join(l.root, "link", "out", "secret.txt"))
	require.NoError(t, err)
	assert.Equal(t, "CANARY", string(data))
	data, err = store.ReadFile(filepath.Join(l.root, "link", "back"))
	require.NoError(t, err)
	assert.Equal(t, "IN", string(data))
}

// An alias whose item is gone is reported as missing, wherever it led.
func TestAliasToNothingOutside(t *testing.T) {
	l := newLibrary(t)
	require.NoError(t, os.Symlink(filepath.Join(l.outside, "gone"), filepath.Join(l.root, "link")))

	_, err := NewOSFileStore(l.root).Stat(filepath.Join(l.root, "link"))

	assert.ErrorIs(t, err, fs.ErrNotExist)
}

// A move between the library and a folder that an alias leads out to is refused as one between
// two disks is: the system can hold a move to one folder only.
func TestRenameAcrossAnAliasOutOfTheLibrary(t *testing.T) {
	l := newLibrary(t)
	require.NoError(t, os.Symlink(l.outside, filepath.Join(l.root, "link")))
	store := NewOSFileStore(l.root)

	err := store.Rename(filepath.Join(l.root, "in.txt"), filepath.Join(l.root, "link", "in.txt"))

	assert.ErrorIs(t, err, syscall.EXDEV)
	assert.FileExists(t, filepath.Join(l.root, "in.txt"))
	assert.NoFileExists(t, filepath.Join(l.outside, "in.txt"))
}

func TestAliasLoopEnds(t *testing.T) {
	l := newLibrary(t)
	require.NoError(t, os.Symlink(filepath.Join(l.root, "b"), filepath.Join(l.root, "a")))
	require.NoError(t, os.Symlink(filepath.Join(l.root, "a"), filepath.Join(l.root, "b")))

	_, err := NewOSFileStore(l.root).Stat(filepath.Join(l.root, "a", "x"))

	assert.ErrorIs(t, err, syscall.ELOOP)
}

// A file root that is itself reached through an alias, and aliases written with the root's real
// path, are inside.
func TestRootReachedThroughAnAlias(t *testing.T) {
	l := newLibrary(t)
	alias := filepath.Join(l.base, "library")
	require.NoError(t, os.Symlink(l.root, alias))
	real, err := filepath.EvalSymlinks(l.root)
	require.NoError(t, err)
	require.NoError(t, os.Symlink(filepath.Join(real, "in.txt"), filepath.Join(l.root, "sub", "by-real-path")))
	require.NoError(t, os.Symlink(filepath.Join(alias, "in.txt"), filepath.Join(l.root, "sub", "by-given-path")))
	store := NewOSFileStore(alias)

	for _, name := range []string{"by-real-path", "by-given-path"} {
		data, err := store.ReadFile(filepath.Join(alias, "sub", name))
		require.NoError(t, err, name)
		assert.Equal(t, "IN", string(data), name)
	}
	_, err = store.ReadFile(filepath.Join(real, "in.txt"))
	assert.NoError(t, err, "a path that the store resolved itself")
}

// A file root that the operator replaces while the server runs is served from its new folder.
func TestReplacedRootIsNoticed(t *testing.T) {
	interval := rootCheckInterval
	rootCheckInterval = 0
	t.Cleanup(func() { rootCheckInterval = interval })
	l := newLibrary(t)
	store := NewOSFileStore(l.root)
	_, err := store.ReadFile(filepath.Join(l.root, "in.txt"))
	require.NoError(t, err)

	require.NoError(t, os.Rename(l.root, l.root+".old"))
	require.NoError(t, os.Mkdir(l.root, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(l.root, "in.txt"), []byte("NEW"), 0o644))

	data, err := store.ReadFile(filepath.Join(l.root, "in.txt"))
	require.NoError(t, err)
	assert.Equal(t, "NEW", string(data))
}

// A file root that does not exist yet is served once it does.
func TestRootMadeLater(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Files")
	store := NewOSFileStore(root)
	_, err := store.Stat(filepath.Join(root, "a"))
	require.ErrorIs(t, err, fs.ErrNotExist)

	require.NoError(t, os.Mkdir(root, 0o755))

	require.NoError(t, store.WriteFile(filepath.Join(root, "a"), nil, 0o644))
}

// aliasRequests are requests that go through the folder alias "link" in the file root.
func aliasRequests() map[string]struct {
	handler HandlerFunc
	kind    hotline.TranType
	fields  []hotline.Field
} {
	name := func(id hotline.FieldType, s string) hotline.Field { return hotline.NewField(id, []byte(s)) }
	at := func(id hotline.FieldType, items ...string) hotline.Field {
		return hotline.NewField(id, rawFilePath(items...))
	}
	const fileName, filePath, newPath = hotline.FieldFileName, hotline.FieldFilePath, hotline.FieldFileNewPath
	return map[string]struct {
		handler HandlerFunc
		kind    hotline.TranType
		fields  []hotline.Field
	}{
		"list":            {HandleGetFileNameList, hotline.TranGetFileNameList, []hotline.Field{at(filePath, "link")}},
		"info":            {HandleGetFileInfo, hotline.TranGetFileInfo, []hotline.Field{name(fileName, "secret.txt"), at(filePath, "link")}},
		"comment":         {HandleSetFileInfo, hotline.TranSetFileInfo, []hotline.Field{name(fileName, "secret.txt"), at(filePath, "link"), name(hotline.FieldFileComment, "x")}},
		"rename":          {HandleSetFileInfo, hotline.TranSetFileInfo, []hotline.Field{name(fileName, "secret.txt"), at(filePath, "link"), name(hotline.FieldFileNewName, "got")}},
		"delete":          {HandleDeleteFile, hotline.TranDeleteFile, []hotline.Field{name(fileName, "secret.txt"), at(filePath, "link")}},
		"move out":        {HandleMoveFile, hotline.TranMoveFile, []hotline.Field{name(fileName, "secret.txt"), at(filePath, "link"), at(newPath, "sub")}},
		"move in":         {HandleMoveFile, hotline.TranMoveFile, []hotline.Field{name(fileName, "in.txt"), at(newPath, "link")}},
		"alias in":        {HandleMakeAlias, hotline.TranMakeFileAlias, []hotline.Field{name(fileName, "in.txt"), at(newPath, "link")}},
		"alias from":      {HandleMakeAlias, hotline.TranMakeFileAlias, []hotline.Field{name(fileName, "secret.txt"), at(filePath, "link"), at(newPath, "sub")}},
		"new folder":      {HandleNewFolder, hotline.TranNewFolder, []hotline.Field{name(fileName, "made"), at(filePath, "link")}},
		"download":        {HandleDownloadFile, hotline.TranDownloadFile, []hotline.Field{name(fileName, "secret.txt"), at(filePath, "link")}},
		"download folder": {HandleDownloadFolder, hotline.TranDownloadFldr, []hotline.Field{name(fileName, "deep"), at(filePath, "link")}},
		"upload":          {HandleUploadFile, hotline.TranUploadFile, []hotline.Field{name(fileName, "new.txt"), at(filePath, "link")}},
	}
}

// Requests act through an alias that leads out of the library as they do through any folder. Only
// a move across the alias is refused.
func TestRequestsFollowAliasesOutOfTheLibrary(t *testing.T) {
	for request, tc := range aliasRequests() {
		t.Run(request, func(t *testing.T) {
			l := newLibrary(t)
			require.NoError(t, os.Symlink(l.outside, filepath.Join(l.root, "link")))
			cc := newRenameTestClient(t, l.root, "utf8")
			cc.Account.Access = hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255}
			cc.ClientFileTransferMgr = NewClientFileTransferMgr()
			cc.Server.FileTransferMgr = NewMemFileTransferMgr()
			cc.Server.Downloads = nil // this client has no session for a queue to follow
			req := NewTransaction(tc.kind, cc.ID, tc.fields...)

			replies := tc.handler(cc, &req)

			require.Len(t, replies, 1)
			if strings.HasPrefix(request, "move") {
				assert.NotZero(t, replies[0].ErrorCode)
				assert.FileExists(t, filepath.Join(l.outside, "secret.txt"))
				assert.FileExists(t, filepath.Join(l.root, "in.txt"))
				return
			}
			assert.Zero(t, replies[0].ErrorCode, string(replies[0].Field(hotline.FieldError).Data))
			switch request {
			case "rename":
				assert.FileExists(t, filepath.Join(l.outside, "got"))
			case "delete":
				assert.NoFileExists(t, filepath.Join(l.outside, "secret.txt"))
			case "new folder":
				assert.DirExists(t, filepath.Join(l.outside, "made"))
			case "alias in":
				assert.FileExists(t, filepath.Join(l.outside, "in.txt"))
			}
		})
	}
}

// An upload through an alias that leads out of the library lands where the alias leads.
func TestUploadFollowsAnAliasOutOfTheLibrary(t *testing.T) {
	l := newLibrary(t)
	require.NoError(t, os.Symlink(l.outside, filepath.Join(l.root, "link")))
	file := flatFileBytes("new.txt", []byte("data"), nil)

	err := UploadHandler(readWriter{r: bytes.NewReader(file)}, filepath.Join(l.root, "link", "new.txt"), folderTransfer(1, true), NewOSFileStore(l.root), slog.New(slog.DiscardHandler), true)

	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(l.outside, "new.txt"))
	require.NoError(t, err)
	assert.Equal(t, "data", string(data))
}

// A folder lists the aliases in it that lead out of the library like any other item.
func TestListingShowsAliasesThatLeadOut(t *testing.T) {
	l := newLibrary(t)
	require.NoError(t, os.Symlink(l.outside, filepath.Join(l.root, "link")))
	require.NoError(t, os.Symlink(filepath.Join(l.outside, "secret.txt"), filepath.Join(l.root, "file-link")))
	for _, viewDropBoxes := range []bool{true, false} {
		cc := newRenameTestClient(t, l.root, "utf8")
		if viewDropBoxes {
			cc.Account.Access.Set(hotline.AccessViewDropBoxes)
		}
		req := NewTransaction(hotline.TranGetFileNameList, cc.ID)

		replies := HandleGetFileNameList(cc, &req)

		require.Len(t, replies, 1)
		require.Zero(t, replies[0].ErrorCode)
		assert.Equal(t, []string{"file-link", "in.txt", "link", "sub"}, listedNames(t, replies[0]))
	}
}

// A client without View Drop Boxes lists a folder through an alias that leads out of the library,
// and downloads a file through one, when it is the first that anything asks of the alias.
func TestFirstReadThroughAnAliasThatLeadsOut(t *testing.T) {
	l := newLibrary(t)
	require.NoError(t, os.Symlink(l.outside, filepath.Join(l.root, "link")))
	require.NoError(t, os.Symlink(filepath.Join(l.outside, "secret.txt"), filepath.Join(l.root, "file-link")))
	cc := newRenameTestClient(t, l.root, "utf8")
	require.False(t, cc.Authorize(hotline.AccessViewDropBoxes))

	entries, err := cc.ReadFileStore().ReadDir(filepath.Join(l.root, "link"))
	require.NoError(t, err)
	assert.NotEmpty(t, entries)

	cc = newRenameTestClient(t, l.root, "utf8") // a store that has followed nothing yet
	_, err = cc.ReadFileStore().ReadFile(filepath.Join(l.root, "file-link"))
	require.NoError(t, err)
}

func listedNames(t *testing.T, reply Transaction) []string {
	t.Helper()
	var names []string
	for _, field := range reply.Fields {
		var file hotline.FileNameWithInfo
		require.NoError(t, file.UnmarshalBinary(field.Data))
		names = append(names, string(file.Name))
	}
	return names
}

// An account's own file root is served, and nothing beside it.
func TestAccountRootIsServed(t *testing.T) {
	l := newLibrary(t)
	srv, err := NewServer(WithConfig(Config{FileRoot: l.root}), WithLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	cc := srv.NewClientConn(nil, "127.0.0.1:1")
	cc.Account = &Account{FileRoot: filepath.Join(l.outside, "deep")}

	_, err = srv.FS.Stat(filepath.Join(l.outside, "deep", "secret.txt"))
	require.ErrorIs(t, err, ErrOutsideFileRoot)

	_, err = srv.FS.Stat(filepath.Join(cc.FileRoot(), "secret.txt"))
	assert.NoError(t, err)
	_, err = srv.FS.Stat(filepath.Join(l.outside, "secret.txt"))
	assert.ErrorIs(t, err, ErrOutsideFileRoot)
}

// An account's root inside the library is part of the library: an item moves into it, and it is
// deleted, as any other folder is.
func TestOSFileStoreNestedRoots(t *testing.T) {
	library := t.TempDir()
	home := filepath.Join(library, "home", "alice")
	require.NoError(t, os.MkdirAll(home, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(library, "a.txt"), []byte("a"), 0o644))

	store := NewOSFileStore(library)
	store.AllowRoot(home) // as when alice logs in
	_, err := store.Stat(home)
	require.NoError(t, err)

	require.NoError(t, store.Rename(filepath.Join(library, "a.txt"), filepath.Join(home, "a.txt")))
	assert.FileExists(t, filepath.Join(home, "a.txt"))
	require.NoError(t, store.Rename(filepath.Join(home, "a.txt"), filepath.Join(library, "b.txt")))
	assert.FileExists(t, filepath.Join(library, "b.txt"))

	require.NoError(t, store.RemoveAll(home))
	assert.NoDirExists(t, home)
}
