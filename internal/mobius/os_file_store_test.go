package mobius

import (
	"bytes"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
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

// An alias that leads out of the served folders is not followed, to read or to change anything.
func TestStoreDoesNotFollowAliasesOutOfItsFolders(t *testing.T) {
	for alias, tc := range aliasesOut {
		for op, run := range storeOps {

			t.Run(alias+"/"+op, func(t *testing.T) {
				l := newLibrary(t)
				tc.make(t, l)
				name := filepath.Join(append([]string{l.root}, tc.path...)...)
				if len(tc.path) == 1 && slices.Contains([]string{"readdir", "new file", "mkdir", "readlink", "remove", "removeall", "rename", "symlink"}, op) {
					t.Skip("acts on the alias itself or beside it, inside the library")
				}
				before := snapshot(t, l.outside)

				err := run(NewOSFileStore(l.root), name)

				if len(tc.path) == 1 && op == "walk" {
					require.NoError(t, err, "a walk visits an alias without following it")
				} else {
					assert.ErrorIs(t, err, ErrOutsideFileRoot)
				}
				assert.Equal(t, before, snapshot(t, l.outside))
			})
		}
	}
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

// The same aliases work once the operator has named the folder that they lead to.
func TestStoreFollowsAliasesIntoLinkedFolders(t *testing.T) {
	for alias, tc := range aliasesOut {
		t.Run(alias, func(t *testing.T) {
			l := newLibrary(t)
			tc.make(t, l)
			name := filepath.Join(append([]string{l.root}, tc.path...)...)
			store := NewOSFileStore(l.root, l.outside)
			if alias == "the root's parent" {
				store = NewOSFileStore(l.root, l.base)
			}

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

// An alias that leads into a linked folder may lead on from there, but not out of it.
func TestLinkedFolderIsHeldToo(t *testing.T) {
	l := newLibrary(t)
	linked := filepath.Join(l.base, "linked")
	require.NoError(t, os.Mkdir(linked, 0o755))
	require.NoError(t, os.Symlink(linked, filepath.Join(l.root, "link")))
	require.NoError(t, os.Symlink(l.outside, filepath.Join(linked, "out")))
	require.NoError(t, os.Symlink(filepath.Join(l.root, "in.txt"), filepath.Join(linked, "back")))
	store := NewOSFileStore(l.root, linked)

	_, err := store.ReadFile(filepath.Join(l.root, "link", "out", "secret.txt"))
	assert.ErrorIs(t, err, ErrOutsideFileRoot)
	data, err := store.ReadFile(filepath.Join(l.root, "link", "back"))
	require.NoError(t, err)
	assert.Equal(t, "IN", string(data))
}

// A move from one served folder into another is refused as one between two disks is: the system
// can hold a move to one folder only.
func TestRenameBetweenServedFolders(t *testing.T) {
	l := newLibrary(t)
	require.NoError(t, os.Symlink(l.outside, filepath.Join(l.root, "link")))
	store := NewOSFileStore(l.root, l.outside)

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
		"upload":          {HandleUploadFile, hotline.TranUploadFile, []hotline.Field{name(fileName, "secret.txt"), at(filePath, "link"), name(hotline.FieldFileTransferOptions, "\x00\x01")}},
	}
}

// No request reads or changes anything through an alias that leads out of the library, even from
// an account with every privilege.
func TestRequestsCannotFollowAliasesOutOfTheLibrary(t *testing.T) {
	for request, tc := range aliasRequests() {
		t.Run(request, func(t *testing.T) {
			l := newLibrary(t)
			require.NoError(t, os.Symlink(l.outside, filepath.Join(l.root, "link")))
			require.NoError(t, os.WriteFile(filepath.Join(l.outside, "secret.txt.incomplete"), []byte("PART"), 0o644))
			before := snapshot(t, l.base)
			cc := newRenameTestClient(t, l.root, "utf8")
			cc.Account.Access = hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255}
			cc.ClientFileTransferMgr = NewClientFileTransferMgr()
			cc.Server.FileTransferMgr = NewMemFileTransferMgr()
			req := NewTransaction(tc.kind, cc.ID, tc.fields...)

			replies := tc.handler(cc, &req)

			require.Len(t, replies, 1)
			if request == "upload" {
				// The request only reserves a transfer. It must not tell of the partial file.
				assert.Empty(t, replies[0].Field(hotline.FieldFileResumeData).Data)
			} else {
				assert.NotZero(t, replies[0].ErrorCode)
			}
			assert.Equal(t, before, snapshot(t, l.base))
		})
	}
}

// An upload through an alias that leads out of the library writes nothing.
func TestUploadCannotFollowAnAliasOutOfTheLibrary(t *testing.T) {
	l := newLibrary(t)
	require.NoError(t, os.Symlink(l.outside, filepath.Join(l.root, "link")))
	before := snapshot(t, l.base)
	file := flatFileBytes("new.txt", []byte("evil"), nil)
	encodedPath := rawFilePath("new.txt")
	size := len(encodedPath) + 2
	fileSize := u32b(len(file))
	item := append(append(append([]byte{byte(size >> 8), byte(size), 0, 0}, encodedPath...), fileSize[:]...), file...)

	fileErr := UploadHandler(readWriter{r: bytes.NewReader(file)}, filepath.Join(l.root, "link", "new.txt"), folderTransfer(1, true), NewOSFileStore(l.root), slog.New(slog.DiscardHandler), true)
	folderErr := UploadFolderHandler(readWriter{r: bytes.NewReader(item)}, filepath.Join(l.root, "link", "folder"), folderTransfer(1, true), NewOSFileStore(l.root), slog.New(slog.DiscardHandler), true)

	assert.ErrorIs(t, fileErr, ErrOutsideFileRoot)
	assert.ErrorIs(t, folderErr, ErrOutsideFileRoot)
	assert.Equal(t, before, snapshot(t, l.base))
}

// A folder with such an alias in it is still listed, without the alias.
func TestListingLeavesOutAliasesThatLeadOut(t *testing.T) {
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
		assert.Equal(t, []string{"in.txt", "sub"}, listedNames(t, replies[0]))
	}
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

// The folders named by LinkedFolders in the configuration are served, a relative one from where
// the file root is, and the operator is told once of an alias that is not followed.
func TestServerServesLinkedFolders(t *testing.T) {
	l := newLibrary(t)
	require.NoError(t, os.Symlink(l.outside, filepath.Join(l.root, "link")))
	require.NoError(t, os.Symlink(filepath.Join(l.outside, "deep"), filepath.Join(l.root, "deep-link")))
	var log bytes.Buffer
	srv, err := NewServer(
		WithConfig(Config{FileRoot: l.root, LinkedFolders: []string{filepath.Join("outside", "deep")}}),
		WithAccountFileRootResolver(func(dir string) string { return filepath.Join(l.base, dir) }),
		WithLogger(slog.New(slog.NewTextHandler(&log, nil))),
	)
	require.NoError(t, err)

	_, linkedErr := srv.FS.ReadFile(filepath.Join(l.root, "deep-link", "secret.txt"))
	_, err = srv.FS.ReadFile(filepath.Join(l.root, "link", "secret.txt"))
	_, _ = srv.FS.ReadFile(filepath.Join(l.root, "link", "secret.txt"))

	assert.NoError(t, linkedErr)
	assert.ErrorIs(t, err, ErrOutsideFileRoot)
	assert.Equal(t, 1, strings.Count(log.String(), "Not following an alias"), log.String())
	assert.Contains(t, log.String(), l.outside)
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
