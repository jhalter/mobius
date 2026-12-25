package mobius

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
)

func dropBoxClient(t *testing.T) *ClientConn {
	t.Helper()
	store := NewMemFileStore()
	require.NoError(t, store.WriteFile("Files/Public/Team DROP BOX/doc.txt", []byte("direct"), 0644))
	require.NoError(t, store.WriteFile("Files/Public/Team DROP BOX/private/doc.txt", []byte("private"), 0644))
	require.NoError(t, store.WriteFile("Files/Public/Drop Box instructions.txt", []byte("ok"), 0644))

	account := &Account{Login: "guest"}
	account.Access.Set(hotline.AccessDownloadFile)
	account.Access.Set(hotline.AccessDownloadFolder)
	account.Access.Set(hotline.AccessUploadFile)
	account.Access.Set(hotline.AccessUploadFolder)
	return &ClientConn{
		Account:               account,
		Logger:                NewTestLogger(),
		ClientFileTransferMgr: NewClientFileTransferMgr(),
		Server: &Server{
			FS:              store,
			FileTransferMgr: NewMemFileTransferMgr(),
			Config:          Config{FileRoot: "Files"},
			TextDecoder:     charmap.Macintosh.NewDecoder(),
			TextEncoder:     charmap.Macintosh.NewEncoder(),
		},
	}
}

func TestDropBoxReadPermissions(t *testing.T) {
	resume, err := hotline.FileResumeData{
		Forks: []hotline.ForkOffset{{Fork: hotline.ForkTypeDATA, Offset: 1}},
	}.MarshalBinary()
	require.NoError(t, err)

	parent := hotline.NewField(hotline.FieldFilePath, encodeFilePath("Public"))
	box := hotline.NewField(hotline.FieldFilePath, encodeFilePath("Public/Team DROP BOX"))
	nested := hotline.NewField(hotline.FieldFilePath, encodeFilePath("Public/Team DROP BOX/private"))
	doc := hotline.NewField(hotline.FieldFileName, []byte("doc.txt"))
	for _, tc := range []struct {
		name    string
		handler HandlerFunc
		kind    hotline.TranType
		fields  []hotline.Field
		want    string
	}{
		{"list", HandleGetFileNameList, hotline.TranGetFileNameList, []hotline.Field{box}, ""},
		{"nested list", HandleGetFileNameList, hotline.TranGetFileNameList, []hotline.Field{nested}, ""},
		{"metadata", HandleGetFileInfo, hotline.TranGetFileInfo, []hotline.Field{nested, doc}, ErrMsgNotAllowedViewDropBoxes},
		{"file", HandleDownloadFile, hotline.TranDownloadFile, []hotline.Field{box, doc}, macText(ErrMsgDownloadDropBoxTemplate, "doc.txt")},
		{"nested file", HandleDownloadFile, hotline.TranDownloadFile, []hotline.Field{nested, doc}, macText(ErrMsgDownloadDropBoxTemplate, "doc.txt")},
		{"preview", HandleDownloadFile, hotline.TranDownloadFile, []hotline.Field{nested, doc, hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 2})}, macText(ErrMsgDownloadDropBoxTemplate, "doc.txt")},
		{"resume", HandleDownloadFile, hotline.TranDownloadFile, []hotline.Field{nested, doc, hotline.NewField(hotline.FieldFileResumeData, resume)}, macText(ErrMsgDownloadDropBoxTemplate, "doc.txt")},
		{"folder", HandleDownloadFolder, hotline.TranDownloadFldr, []hotline.Field{parent, hotline.NewField(hotline.FieldFileName, []byte("Team DROP BOX"))}, macText(ErrMsgDownloadFldrDropBoxTemplate, "Team DROP BOX")},
		{"nested folder", HandleDownloadFolder, hotline.TranDownloadFldr, []hotline.Field{box, hotline.NewField(hotline.FieldFileName, []byte("private"))}, macText(ErrMsgDownloadFldrDropBoxTemplate, "private")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := dropBoxClient(t)
			tr := NewTransaction(tc.kind, cc.ID, tc.fields...)
			reply := tc.handler(cc, &tr)
			require.Len(t, reply, 1)
			if tc.kind == hotline.TranGetFileNameList {
				// It looks empty, so that it can still be opened and uploaded to.
				require.Zero(t, reply[0].ErrorCode)
				require.Empty(t, reply[0].Fields)
			} else {
				require.NotZero(t, reply[0].ErrorCode)
				require.Equal(t, tc.want, string(reply[0].Field(hotline.FieldError).Data))
			}
			require.Empty(t, reply[0].Field(hotline.FieldRefNum).Data)
			require.Empty(t, cc.ClientFileTransferMgr.Get(FileDownload))
			require.Empty(t, cc.ClientFileTransferMgr.Get(FolderDownload))

			cc.Account.Access.Set(hotline.AccessViewDropBoxes)
			reply = tc.handler(cc, &tr)
			require.Len(t, reply, 1)
			require.Zero(t, reply[0].ErrorCode)
			require.NotEmpty(t, reply[0].Fields)
		})
	}
}

func TestDropBoxParentAndUploads(t *testing.T) {
	cc := dropBoxClient(t)
	parent := hotline.NewField(hotline.FieldFilePath, encodeFilePath("Public"))
	list := NewTransaction(hotline.TranGetFileNameList, cc.ID, parent)
	reply := HandleGetFileNameList(cc, &list)
	require.Len(t, reply[0].Fields, 2)
	var box hotline.FileNameWithInfo
	err := box.UnmarshalBinary(reply[0].Fields[1].Data)
	require.NoError(t, err)
	require.Equal(t, "Team DROP BOX", string(box.Name))
	require.Zero(t, box.Size, "the parent listing must not disclose the item count")

	file := NewTransaction(hotline.TranDownloadFile, cc.ID, parent,
		hotline.NewField(hotline.FieldFileName, []byte("Drop Box instructions.txt")))
	require.Zero(t, HandleDownloadFile(cc, &file)[0].ErrorCode)

	folder := NewTransaction(hotline.TranDownloadFldr, cc.ID, hotline.NewField(hotline.FieldFileName, []byte("Public")))
	reply = HandleDownloadFolder(cc, &folder)
	require.Zero(t, reply[0].ErrorCode)
	require.Equal(t, []byte{0, 1}, reply[0].Field(hotline.FieldFolderItemCount).Data)
	require.Equal(t, []byte{0, 0, 0, 2}, reply[0].Field(hotline.FieldTransferSize).Data)

	dest := hotline.NewField(hotline.FieldFilePath, encodeFilePath("Public/Team DROP BOX"))
	name := hotline.NewField(hotline.FieldFileName, []byte("deposit"))
	size := hotline.NewField(hotline.FieldTransferSize, []byte{0, 0, 0, 1})
	upload := NewTransaction(hotline.TranUploadFile, cc.ID, dest, name, size)
	require.Zero(t, HandleUploadFile(cc, &upload)[0].ErrorCode)
	upload = NewTransaction(hotline.TranUploadFldr, cc.ID, dest, name, size, hotline.NewField(hotline.FieldFolderItemCount, []byte{0, 1}))
	require.Zero(t, HandleUploadFolder(cc, &upload)[0].ErrorCode)
}

// dropBoxManager is a client that may rename, move, delete, alias and comment on files, but may
// not view Drop Boxes.
func dropBoxManager(t *testing.T) *ClientConn {
	t.Helper()
	cc := dropBoxClient(t)
	for _, bit := range []hotline.Access{
		hotline.AccessRenameFile, hotline.AccessRenameFolder, hotline.AccessMoveFile, hotline.AccessMoveFolder,
		hotline.AccessDeleteFile, hotline.AccessDeleteFolder, hotline.AccessMakeAlias,
		hotline.AccessSetFileComment, hotline.AccessSetFolderComment,
	} {
		cc.Account.Access.Set(bit)
	}
	return cc
}

// Changing an item in a Drop Box could expose it: renaming the folder removes "drop box" from its
// name, and moving a file out puts it in a readable folder. Clients that cannot view Drop Boxes
// must not change what is in one.
func TestDropBoxChangesRequireViewPermission(t *testing.T) {
	public := hotline.NewField(hotline.FieldFilePath, encodeFilePath("Public"))
	box := hotline.NewField(hotline.FieldFilePath, encodeFilePath("Public/Team DROP BOX"))
	nested := hotline.NewField(hotline.FieldFilePath, encodeFilePath("Public/Team DROP BOX/private"))
	boxName := hotline.NewField(hotline.FieldFileName, []byte("Team DROP BOX"))
	doc := hotline.NewField(hotline.FieldFileName, []byte("doc.txt"))
	newName := hotline.NewField(hotline.FieldFileNewName, []byte("Open"))
	toPublic := hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("Public"))
	comment := hotline.NewField(hotline.FieldFileComment, []byte("hi"))

	for _, tc := range []struct {
		name    string
		handler HandlerFunc
		kind    hotline.TranType
		fields  []hotline.Field
	}{
		{"rename the Drop Box", HandleSetFileInfo, hotline.TranSetFileInfo, []hotline.Field{public, boxName, newName}},
		{"rename a file inside", HandleSetFileInfo, hotline.TranSetFileInfo, []hotline.Field{box, doc, newName}},
		{"rename a nested folder", HandleSetFileInfo, hotline.TranSetFileInfo, []hotline.Field{box, hotline.NewField(hotline.FieldFileName, []byte("private")), newName}},
		{"comment on a file inside", HandleSetFileInfo, hotline.TranSetFileInfo, []hotline.Field{nested, doc, comment}},
		{"move a file out", HandleMoveFile, hotline.TranMoveFile, []hotline.Field{box, doc, toPublic}},
		{"move a nested file out", HandleMoveFile, hotline.TranMoveFile, []hotline.Field{nested, doc, toPublic}},
		{"move the Drop Box", HandleMoveFile, hotline.TranMoveFile, []hotline.Field{public, boxName, hotline.NewField(hotline.FieldFileNewPath, nil)}},
		{"delete a file inside", HandleDeleteFile, hotline.TranDeleteFile, []hotline.Field{box, doc}},
		{"delete the Drop Box", HandleDeleteFile, hotline.TranDeleteFile, []hotline.Field{public, boxName}},
		{"alias the Drop Box", HandleMakeAlias, hotline.TranMakeFileAlias, []hotline.Field{public, boxName, toPublic}},
		{"alias a file inside", HandleMakeAlias, hotline.TranMakeFileAlias, []hotline.Field{box, doc, toPublic}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := dropBoxManager(t)
			tr := NewTransaction(tc.kind, cc.ID, tc.fields...)
			res := tc.handler(cc, &tr)
			require.NotEmpty(t, res)
			reply := res[len(res)-1]
			require.NotZero(t, reply.ErrorCode)
			want := ErrMsgNotAllowedViewDropBoxes
			if tc.name == "rename the Drop Box" {
				want = ErrMsgNotAllowedRenameDropBoxes
			}
			require.Equal(t, want, string(reply.Field(hotline.FieldError).Data))

			for _, name := range []string{"Files/Public/Team DROP BOX/doc.txt", "Files/Public/Team DROP BOX/private/doc.txt"} {
				data, err := cc.Server.FS.ReadFile(name)
				require.NoError(t, err, "%s is unchanged", name)
				require.NotEmpty(t, data)
			}
			_, err := cc.Server.FS.Stat("Files/Public/Open")
			require.Error(t, err, "nothing was renamed")
		})
	}
}

// Clients without View Drop Boxes can still manage public items, including ones whose names
// merely mention a Drop Box, and can move files into a Drop Box, which is a deposit.
func TestDropBoxChangesStillAllowed(t *testing.T) {
	public := hotline.NewField(hotline.FieldFilePath, encodeFilePath("Public"))
	instructions := hotline.NewField(hotline.FieldFileName, []byte("Drop Box instructions.txt"))

	t.Run("rename a public file that mentions a Drop Box", func(t *testing.T) {
		cc := dropBoxManager(t)
		tr := NewTransaction(hotline.TranSetFileInfo, cc.ID, public, instructions,
			hotline.NewField(hotline.FieldFileNewName, []byte("Read me.txt")))
		require.Zero(t, HandleSetFileInfo(cc, &tr)[0].ErrorCode)
		_, err := cc.Server.FS.Stat("Files/Public/Read me.txt")
		require.NoError(t, err)
	})

	t.Run("move a public file into the Drop Box", func(t *testing.T) {
		cc := dropBoxManager(t)
		tr := NewTransaction(hotline.TranMoveFile, cc.ID, public, instructions,
			hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("Public/Team DROP BOX")))
		require.Zero(t, HandleMoveFile(cc, &tr)[0].ErrorCode)
		_, err := cc.Server.FS.Stat("Files/Public/Team DROP BOX/Drop Box instructions.txt")
		require.NoError(t, err)
	})

	t.Run("delete a public file that mentions a Drop Box", func(t *testing.T) {
		cc := dropBoxManager(t)
		tr := NewTransaction(hotline.TranDeleteFile, cc.ID, public, instructions)
		require.Zero(t, HandleDeleteFile(cc, &tr)[0].ErrorCode)
	})

	t.Run("View Drop Boxes allows renaming the Drop Box", func(t *testing.T) {
		cc := dropBoxManager(t)
		cc.Account.Access.Set(hotline.AccessViewDropBoxes)
		tr := NewTransaction(hotline.TranSetFileInfo, cc.ID, public,
			hotline.NewField(hotline.FieldFileName, []byte("Team DROP BOX")),
			hotline.NewField(hotline.FieldFileNewName, []byte("Open")))
		require.Zero(t, HandleSetFileInfo(cc, &tr)[0].ErrorCode)
	})
}

func TestDropBoxFolderStream(t *testing.T) {
	store := NewMemFileStore()
	require.NoError(t, store.WriteFile("share/Drop Box/hidden/private", []byte("secret"), 0644))
	require.NoError(t, store.WriteFile("share/public", []byte("visible"), 0644))
	cc := &ClientConn{Account: &Account{}, Server: &Server{FS: store}}
	ft := &FileTransfer{ClientConn: cc, bytesSentCounter: &WriteCounter{}}
	// One initial action and one file. Any extra header would require another action.
	var out bytes.Buffer
	rw := readWriter{r: bytes.NewReader([]byte{0, 1, 0, 1, 0, 3}), w: &out}
	require.NoError(t, DownloadFolderHandler(rw, "share", ft, store, slog.Default(), true))
	require.Contains(t, out.String(), "visible")
	require.NotContains(t, out.String(), "Drop Box")
	require.NotContains(t, out.String(), "secret")
}

func TestDropBoxPermissionRevokedBeforeTransfer(t *testing.T) {
	store := NewMemFileStore()
	require.NoError(t, store.WriteFile("share/Drop Box/doc", []byte("secret"), 0644))
	cc := &ClientConn{
		Account: &Account{}, ClientFileTransferMgr: NewClientFileTransferMgr(),
		Server: &Server{FS: store, FileTransferMgr: NewMemFileTransferMgr()},
	}
	cc.Account.Access.Set(hotline.AccessDownloadFile)
	cc.Account.Access.Set(hotline.AccessDownloadFolder)
	downloadOnly := cc.Account.Access
	cc.Account.Access.Set(hotline.AccessViewDropBoxes)
	file := cc.NewFileTransfer(FileDownload, "share", []byte("doc"), encodeFilePath("Drop Box"), nil)
	folder := cc.NewFileTransfer(FolderDownload, "share", []byte("Drop Box"), nil, nil)
	cc.SetAccountAccess(downloadOnly)
	var out bytes.Buffer
	err := DownloadHandler(&out, "share/Drop Box/doc", file, store, slog.Default(), true)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	require.Empty(t, out.Bytes())
	rw := readWriter{r: bytes.NewReader([]byte{0, 1}), w: &out}
	err = DownloadFolderHandler(rw, "share/Drop Box", folder, store, slog.Default(), true)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	require.Empty(t, out.Bytes())
}

func TestDropBoxAliases(t *testing.T) {
	root := t.TempDir()
	box := filepath.Join(root, "Drop Box")
	require.NoError(t, os.Mkdir(box, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(box, "doc"), []byte("secret"), 0644))
	file := filepath.Join(root, "file-link")
	dir := filepath.Join(root, "dir-link")
	if err := os.Symlink("Drop Box", dir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join("dir-link", "doc"), file))

	cc := &ClientConn{Account: &Account{}, Server: &Server{FS: &OSFileStore{}}}
	store := cc.ReadFileStore()
	_, err := store.ReadDir(dir)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	_, err = store.Stat(filepath.Join(dir, "doc"))
	require.ErrorIs(t, err, ErrDropBoxAccess)
	_, err = store.Open(file)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	_, err = store.ReadFile(file)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	_, err = CalcItemCount(store, dir)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	count, err := CalcItemCount(store, root)
	require.NoError(t, err)
	require.Equal(t, []byte{0, 0}, count)
	size, err := CalcTotalSize(store, root)
	require.NoError(t, err)
	require.Equal(t, []byte{0, 0, 0, 0}, size)

	partial := filepath.Join(root, "partial")
	require.NoError(t, os.Symlink(file, partial+IncompleteFileSuffix))
	_, err = NewFile(store, partial, 0)
	require.ErrorIs(t, err, ErrDropBoxAccess)

	cc.Account.Access.Set(hotline.AccessViewDropBoxes)
	data, err := cc.ReadFileStore().ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "secret", string(data))
}

func TestDropBoxChecksStartAtLibraryRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Drop Box Hosting", "Files")
	box := filepath.Join(root, "Team Drop Box")
	require.NoError(t, os.MkdirAll(box, 0755))
	public := filepath.Join(root, "public.txt")
	require.NoError(t, os.WriteFile(public, []byte("public"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(box, "private"), []byte("private"), 0644))

	for _, tc := range []struct {
		name, serverRoot, accountRoot string
	}{
		{"server", root, ""},
		{"account", "other", root},
		{"symlinked account root", "other", filepath.Join(t.TempDir(), "library")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := &ClientConn{
				Account: &Account{FileRoot: tc.accountRoot},
				Server:  &Server{FS: &OSFileStore{}, Config: Config{FileRoot: tc.serverRoot}},
			}
			cc.Account.Access.Set(hotline.AccessDownloadFile)
			if cc.FileRoot() != root {
				if err := os.Symlink(root, cc.FileRoot()); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			store := cc.ReadFileStore()
			entries, err := store.ReadDir(cc.FileRoot())
			require.NoError(t, err)
			require.Len(t, entries, 2)
			_, err = store.Stat(filepath.Join(cc.FileRoot(), "Team Drop Box", "private"))
			require.ErrorIs(t, err, ErrDropBoxAccess)
			count, err := CalcItemCount(store, cc.FileRoot())
			require.NoError(t, err)
			require.Equal(t, []byte{0, 1}, count)
			ft := &FileTransfer{ClientConn: cc, FileRoot: cc.FileRoot(), Options: []byte{0, 2}, bytesSentCounter: &WriteCounter{}}
			var out bytes.Buffer
			require.NoError(t, DownloadHandler(&out, filepath.Join(cc.FileRoot(), "public.txt"), ft, cc.Server.FS, slog.Default(), true))
			require.True(t, bytes.HasPrefix(out.Bytes(), []byte("public")))
		})
	}
}

func TestDropBoxAliasListing(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "Files")
	box := filepath.Join(base, "Team Drop Box")
	inbox := filepath.Join(base, "inbox")
	for _, dir := range []string{root, box, inbox} {
		require.NoError(t, os.Mkdir(dir, 0755))
	}
	for _, dir := range []string{box, inbox} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "private"), []byte("private"), 0644))
	}
	if err := os.Symlink(inbox, filepath.Join(root, "Drop Box")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	relay := filepath.Join(base, "relay")
	require.NoError(t, os.Symlink(box, relay))
	require.NoError(t, os.Symlink(relay, filepath.Join(root, "incoming")))
	require.NoError(t, os.Symlink(filepath.Join(box, "private"), filepath.Join(root, "file-link")))

	cc := &ClientConn{Account: &Account{}, Server: &Server{FS: &OSFileStore{}, Config: Config{FileRoot: root}}}
	cc.Account.Access.Set(hotline.AccessUploadFile)
	cc.Account.Access.Set(hotline.AccessDownloadFolder)
	store := cc.ReadFileStore()
	fields, err := GetFileNameList(store, root, nil, encoding.Nop.NewEncoder(), slog.Default())
	require.NoError(t, err)
	require.Len(t, fields, 2, "only the two directory aliases should be visible")
	for i, name := range []string{"Drop Box", "incoming"} {
		var item hotline.FileNameWithInfo
		err := item.UnmarshalBinary(fields[i].Data)
		require.NoError(t, err)
		require.Equal(t, name, string(item.Name))
		require.Equal(t, "fldr", string(item.Type[:]))
		require.Zero(t, item.Size)
		alias := filepath.Join(root, name)
		_, err = store.ReadDir(alias)
		require.ErrorIs(t, err, ErrDropBoxAccess)
		_, err = CalcItemCount(store, alias)
		require.ErrorIs(t, err, ErrDropBoxAccess)
		_, err = CalcTotalSize(store, alias)
		require.ErrorIs(t, err, ErrDropBoxAccess)

		var out bytes.Buffer
		rw := readWriter{r: bytes.NewReader([]byte{0, 1}), w: &out}
		ft := &FileTransfer{ClientConn: cc, FileRoot: root, bytesSentCounter: &WriteCounter{}}
		err = DownloadFolderHandler(rw, alias, ft, cc.Server.FS, slog.Default(), true)
		require.ErrorIs(t, err, ErrDropBoxAccess)
		require.Empty(t, out.Bytes())
	}
}
