package mobius

import (
	"encoding/binary"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withoutDropBoxes returns a client with every right but View Drop Boxes, whose reads go through
// the Drop Box rules.
func withoutDropBoxes(t *testing.T) *ClientConn {
	t.Helper()
	cc := fieldValidationClient(t)
	cc.Account.Access = hotline.AccessBitmap{}
	for i := hotline.Access(0); i < 64; i++ {
		if i != hotline.AccessViewDropBoxes {
			cc.Account.Access.Set(i)
		}
	}
	return cc
}

// aliasLibrary fills the library of cc and returns its root:
//
//	Team Drop Box/secret.txt     "secret"
//	Team Drop Box/Sub/inner.txt  "inner"
//	Open/readme.txt              "public"
//	Pub/Published                alias to Team Drop Box
//	Pub/Old Drop Box             alias to Open
//	Pub/Drop Box notes           alias to Open/readme.txt
func aliasLibrary(t *testing.T, cc *ClientConn) string {
	t.Helper()
	root := cc.FileRoot()
	for name, data := range map[string]string{
		"Team Drop Box/secret.txt":    "secret",
		"Team Drop Box/Sub/inner.txt": "inner",
		"Open/readme.txt":             "public",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(data), 0o644))
	}
	require.NoError(t, os.Mkdir(filepath.Join(root, "Pub"), 0o755))
	if err := os.Symlink(filepath.Join(root, "Team Drop Box"), filepath.Join(root, "Pub", "Published")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join(root, "Open"), filepath.Join(root, "Pub", "Old Drop Box")))
	require.NoError(t, os.Symlink(filepath.Join(root, "Open", "readme.txt"), filepath.Join(root, "Pub", "Drop Box notes")))
	return root
}

// listed returns the items of a file list reply by name.
func listed(t *testing.T, reply Transaction) map[string]hotline.FileNameWithInfo {
	t.Helper()
	items := map[string]hotline.FileNameWithInfo{}
	for _, field := range reply.Fields {
		if field.Type != hotline.FieldFileNameWithInfo {
			continue
		}
		var item hotline.FileNameWithInfo
		require.NoError(t, item.UnmarshalBinary(field.Data))
		items[string(item.Name)] = item
	}
	return items
}

// What a client without View Drop Boxes may read is decided by the names in the path that it
// asks for. Where an alias in that path leads does not matter.
func TestDropBoxRuleGoesByTheNamesAskedFor(t *testing.T) {
	t.Run("an alias with another name is read like a folder", func(t *testing.T) {
		cc := withoutDropBoxes(t)
		root := aliasLibrary(t, cc)
		store := cc.ReadFileStore()
		alias := filepath.Join(root, "Pub", "Published")

		data, err := store.ReadFile(filepath.Join(alias, "secret.txt"))
		require.NoError(t, err)
		assert.Equal(t, "secret", string(data))
		entries, err := store.ReadDir(alias)
		require.NoError(t, err)
		assert.Len(t, entries, 2)
		_, err = store.Stat(filepath.Join(alias, "missing.txt"))
		assert.ErrorIs(t, err, fs.ErrNotExist)

		// A download of the alias sends the folder: Sub, Sub/inner.txt and secret.txt.
		count, err := CalcItemCount(store, alias)
		require.NoError(t, err)
		assert.Equal(t, uint16(3), binary.BigEndian.Uint16(count))
		size, err := CalcTotalSize(store, alias)
		require.NoError(t, err)
		assert.Equal(t, uint32(len("secret")+len("inner")), binary.BigEndian.Uint32(size))

		item := listed(t, one(t, HandleGetFileNameList(cc, fileReq(cc, hotline.TranGetFileNameList, "", "", hotline.NewField(hotline.FieldFilePath, encodeFilePath("Pub"))))))["Published"]
		assert.Equal(t, fileTypeFLDR, item.Type)
		assert.Equal(t, uint32(2), item.Size, "the items in the folder are counted")

		info := one(t, HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "Pub", "Published")))
		assert.Equal(t, "Folder Alias", string(info.Field(hotline.FieldFileTypeString).Data))
		info = one(t, HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "Pub/Published", "secret.txt")))
		assert.Equal(t, "secret.txt", string(info.Field(hotline.FieldFileName).Data))

		// Its items are changed like those of a folder too.
		one(t, HandleDeleteFile(cc, fileReq(cc, hotline.TranDeleteFile, "Pub/Published", "secret.txt")))
		assert.NoFileExists(t, filepath.Join(root, "Team Drop Box", "secret.txt"))
	})

	t.Run("an alias named as a Drop Box is one", func(t *testing.T) {
		cc := withoutDropBoxes(t)
		root := aliasLibrary(t, cc)
		store := cc.ReadFileStore()
		alias := filepath.Join(root, "Pub", "Old Drop Box")

		_, err := store.Stat(alias)
		assert.ErrorIs(t, err, errDropBoxDirectory)
		_, err = store.ReadDir(alias)
		assert.ErrorIs(t, err, ErrDropBoxAccess)
		for _, name := range []string{"readme.txt", "missing.txt"} {
			_, err = store.Stat(filepath.Join(alias, name))
			assert.ErrorIs(t, err, ErrDropBoxAccess, name)
			_, err = store.ReadFile(filepath.Join(alias, name))
			assert.ErrorIs(t, err, ErrDropBoxAccess, name)
		}
		_, err = CalcItemCount(store, alias)
		assert.ErrorIs(t, err, ErrDropBoxAccess)

		// It is listed as a folder with nothing in it, and a download of its folder leaves it out.
		items := listed(t, one(t, HandleGetFileNameList(cc, fileReq(cc, hotline.TranGetFileNameList, "", "", hotline.NewField(hotline.FieldFilePath, encodeFilePath("Pub"))))))
		assert.Equal(t, fileTypeFLDR, items["Old Drop Box"].Type)
		assert.Zero(t, items["Old Drop Box"].Size)

		for _, req := range []*Transaction{
			fileReq(cc, hotline.TranGetFileInfo, "Pub/Old Drop Box", "readme.txt"),
			fileReq(cc, hotline.TranDeleteFile, "Pub/Old Drop Box", "readme.txt"),
			fileReq(cc, hotline.TranDeleteFile, "Pub", "Old Drop Box"),
			fileReq(cc, hotline.TranSetFileInfo, "Pub", "Old Drop Box", hotline.NewField(hotline.FieldFileNewName, []byte("Old"))),
		} {
			var reply []Transaction
			switch req.Type {
			case hotline.TranGetFileInfo:
				reply = HandleGetFileInfo(cc, req)
			case hotline.TranDeleteFile:
				reply = HandleDeleteFile(cc, req)
			default:
				reply = HandleSetFileInfo(cc, req)
			}
			require.Len(t, reply, 1)
			assert.Contains(t, []string{ErrMsgNotAllowedViewDropBoxes, ErrMsgNotAllowedRenameDropBoxes}, string(reply[0].Field(hotline.FieldError).Data))
		}
		assert.FileExists(t, filepath.Join(root, "Open", "readme.txt"))

		// The same folder is open under its own name.
		data, err := store.ReadFile(filepath.Join(root, "Open", "readme.txt"))
		require.NoError(t, err)
		assert.Equal(t, "public", string(data))
	})

	t.Run("an alias to a file is no Drop Box whatever its name", func(t *testing.T) {
		cc := withoutDropBoxes(t)
		root := aliasLibrary(t, cc)
		data, err := cc.ReadFileStore().ReadFile(filepath.Join(root, "Pub", "Drop Box notes"))
		require.NoError(t, err)
		assert.Equal(t, "public", string(data))
	})

	t.Run("an alias out of the library is read whatever the folders it leads to are called", func(t *testing.T) {
		cc := withoutDropBoxes(t)
		root := cc.FileRoot()
		far := filepath.Join(t.TempDir(), "Drop Box backups", "shared")
		require.NoError(t, os.MkdirAll(far, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(far, "doc.txt"), []byte("far"), 0o644))
		if err := os.Symlink(far, filepath.Join(root, "Far")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		store := cc.ReadFileStore()
		data, err := store.ReadFile(filepath.Join(root, "Far", "doc.txt"))
		require.NoError(t, err)
		assert.Equal(t, "far", string(data))
		count, err := CalcItemCount(store, filepath.Join(root, "Far"))
		require.NoError(t, err)
		assert.Equal(t, uint16(1), binary.BigEndian.Uint16(count))
	})
}

// A client without View Drop Boxes can make no alias that leads into a Drop Box, which would be
// readable under its name.
func TestNoAliasIntoADropBoxWithoutViewDropBoxes(t *testing.T) {
	cc := withoutDropBoxes(t)
	root := aliasLibrary(t, cc)
	into := hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("Open"))
	for _, req := range []*Transaction{
		fileReq(cc, hotline.TranMakeFileAlias, "", "Team Drop Box", into),
		fileReq(cc, hotline.TranMakeFileAlias, "Team Drop Box", "secret.txt", into),
		fileReq(cc, hotline.TranMakeFileAlias, "Team Drop Box", "Sub", into),
	} {
		reply := HandleMakeAlias(cc, req)
		require.Len(t, reply, 1)
		assert.Equal(t, ErrMsgNotAllowedViewDropBoxes, string(reply[0].Field(hotline.FieldError).Data))
	}
	entries, err := os.ReadDir(filepath.Join(root, "Open"))
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

// An alias is looked at by a client whose reads follow the Drop Box rules as by any other.
func TestAliasRequestsWithoutViewDropBoxes(t *testing.T) {
	t.Run("a comment on an alias", func(t *testing.T) {
		cc := withoutDropBoxes(t)
		root := cc.FileRoot()
		require.NoError(t, os.WriteFile(filepath.Join(root, "orig.zip"), []byte("0123456789"), 0o644))
		require.NoError(t, os.Mkdir(filepath.Join(root, "New"), 0o755))
		into := hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("New"))
		one(t, HandleMakeAlias(cc, fileReq(cc, hotline.TranMakeFileAlias, "", "orig.zip", into)))

		comment := hotline.NewField(hotline.FieldFileComment, []byte("shared"))
		one(t, HandleSetFileInfo(cc, fileReq(cc, hotline.TranSetFileInfo, "New", "orig.zip", comment)))

		original := one(t, HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "", "orig.zip")))
		assert.Equal(t, "shared", string(original.Field(hotline.FieldFileComment).Data))
	})

	t.Run("the deletion of a dead alias", func(t *testing.T) {
		cc := withoutDropBoxes(t)
		root := cc.FileRoot()
		require.NoError(t, os.Symlink(filepath.Join(root, "gone"), filepath.Join(root, "dead")))

		one(t, HandleDeleteFile(cc, fileReq(cc, hotline.TranDeleteFile, "", "dead")))
		_, err := os.Lstat(filepath.Join(root, "dead"))
		assert.ErrorIs(t, err, os.ErrNotExist)

		one(t, HandleGetFileNameList(cc, fileReq(cc, hotline.TranGetFileNameList, "", "")))
	})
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

	cc := &ClientConn{Account: &Account{}, Server: &Server{FS: tempStore(), Config: Config{FileRoot: root}}}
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

// shortNameStore is a filesystem that also knows an item called "Team Drop Box" by a short name,
// as Windows does.
type shortNameStore struct{ *OSFileStore }

func (shortNameStore) long(name string) string {
	return strings.ReplaceAll(name, "DROPBO~1", "Team Drop Box")
}
func (s shortNameStore) storedPath(name string) (string, error) {
	return s.OSFileStore.storedPath(s.long(name))
}
func (s shortNameStore) resolvePath(name string) (string, error) {
	return s.OSFileStore.resolvePath(s.long(name))
}
func (s shortNameStore) Stat(name string) (fs.FileInfo, error) {
	return s.OSFileStore.Stat(s.long(name))
}
func (s shortNameStore) ReadFile(name string) ([]byte, error) {
	return s.OSFileStore.ReadFile(s.long(name))
}
func (s shortNameStore) ReadDir(name string) ([]fs.DirEntry, error) {
	return s.OSFileStore.ReadDir(s.long(name))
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
			cc.Server.FS = shortNameStore{tempStore()}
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

// Nor is a Drop Box read under such a name, be it a folder or an alias named as one.
func TestDropBoxReadsSeeTheStoredName(t *testing.T) {
	for _, kind := range []string{"folder", "alias"} {
		t.Run(kind, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "Files")
			open := filepath.Join(root, "Open~1")
			require.NoError(t, os.MkdirAll(open, 0755))
			box := filepath.Join(root, "Team Drop Box")
			if kind == "folder" {
				require.NoError(t, os.Mkdir(box, 0755))
				require.NoError(t, os.WriteFile(filepath.Join(box, "secret.txt"), []byte("secret"), 0644))
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(open, "secret.txt"), []byte("secret"), 0644))
				if err := os.Symlink(open, box); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			require.NoError(t, os.WriteFile(filepath.Join(open, "readme.txt"), []byte("public"), 0644))

			store := dropBoxRules(shortNameStore{tempStore()}, root)
			short := filepath.Join(root, "DROPBO~1")
			_, err := store.Stat(short)
			assert.ErrorIs(t, err, errDropBoxDirectory)
			_, err = store.ReadDir(short)
			assert.ErrorIs(t, err, ErrDropBoxAccess)
			for _, name := range []string{"secret.txt", "missing.txt"} {
				_, err = store.Stat(filepath.Join(short, name))
				assert.ErrorIs(t, err, ErrDropBoxAccess, name)
				_, err = store.ReadFile(filepath.Join(short, name))
				assert.ErrorIs(t, err, ErrDropBoxAccess, name)
			}

			// A tilde in a name that is no Drop Box's keeps nothing from being read.
			data, err := store.ReadFile(filepath.Join(open, "readme.txt"))
			require.NoError(t, err)
			assert.Equal(t, "public", string(data))
		})
	}
}
