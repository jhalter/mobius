package mobius

import (
	"testing"

	"github.com/jhalter/mobius/hotline"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/charmap"
)

func dropBoxClient(t *testing.T) *hotline.ClientConn {
	t.Helper()
	store := hotline.NewMemFileStore()
	require.NoError(t, store.WriteFile("Files/Public/Team DROP BOX/doc.txt", []byte("direct"), 0644))
	require.NoError(t, store.WriteFile("Files/Public/Team DROP BOX/private/doc.txt", []byte("private"), 0644))
	require.NoError(t, store.WriteFile("Files/Public/Drop Box instructions.txt", []byte("ok"), 0644))

	account := &hotline.Account{Login: "guest"}
	account.Access.Set(hotline.AccessDownloadFile)
	account.Access.Set(hotline.AccessDownloadFolder)
	account.Access.Set(hotline.AccessUploadFile)
	account.Access.Set(hotline.AccessUploadFolder)
	return &hotline.ClientConn{
		Account:               account,
		Logger:                NewTestLogger(),
		ClientFileTransferMgr: hotline.NewClientFileTransferMgr(),
		Server: &hotline.Server{
			FS:              store,
			FileTransferMgr: hotline.NewMemFileTransferMgr(),
			Config:          hotline.Config{FileRoot: "Files"},
			TextDecoder:     charmap.Macintosh.NewDecoder(),
			TextEncoder:     charmap.Macintosh.NewEncoder(),
		},
	}
}

func TestDropBoxReadPermissions(t *testing.T) {
	resume, err := hotline.NewFileResumeData([]hotline.ForkInfoList{
		*hotline.NewForkInfoList([]byte{0, 0, 0, 1}),
	}).BinaryMarshal()
	require.NoError(t, err)

	parent := hotline.NewField(hotline.FieldFilePath, hotline.EncodeFilePath("Public"))
	box := hotline.NewField(hotline.FieldFilePath, hotline.EncodeFilePath("Public/Team DROP BOX"))
	nested := hotline.NewField(hotline.FieldFilePath, hotline.EncodeFilePath("Public/Team DROP BOX/private"))
	doc := hotline.NewField(hotline.FieldFileName, []byte("doc.txt"))
	for _, tc := range []struct {
		name    string
		handler hotline.HandlerFunc
		kind    hotline.TranType
		fields  []hotline.Field
	}{
		{"list", HandleGetFileNameList, hotline.TranGetFileNameList, []hotline.Field{box}},
		{"nested list", HandleGetFileNameList, hotline.TranGetFileNameList, []hotline.Field{nested}},
		{"metadata", HandleGetFileInfo, hotline.TranGetFileInfo, []hotline.Field{nested, doc}},
		{"file", HandleDownloadFile, hotline.TranDownloadFile, []hotline.Field{box, doc}},
		{"nested file", HandleDownloadFile, hotline.TranDownloadFile, []hotline.Field{nested, doc}},
		{"preview", HandleDownloadFile, hotline.TranDownloadFile, []hotline.Field{nested, doc, hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 2})}},
		{"resume", HandleDownloadFile, hotline.TranDownloadFile, []hotline.Field{nested, doc, hotline.NewField(hotline.FieldFileResumeData, resume)}},
		{"folder", HandleDownloadFolder, hotline.TranDownloadFldr, []hotline.Field{parent, hotline.NewField(hotline.FieldFileName, []byte("Team DROP BOX"))}},
		{"nested folder", HandleDownloadFolder, hotline.TranDownloadFldr, []hotline.Field{box, hotline.NewField(hotline.FieldFileName, []byte("private"))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := dropBoxClient(t)
			tr := hotline.NewTransaction(tc.kind, cc.ID, tc.fields...)
			reply := tc.handler(cc, &tr)
			require.Len(t, reply, 1)
			require.NotZero(t, reply[0].ErrorCode)
			require.Equal(t, ErrMsgNotAllowedViewDropBoxes, string(reply[0].GetField(hotline.FieldError).Data))
			require.Empty(t, reply[0].GetField(hotline.FieldRefNum).Data)
			require.Empty(t, cc.ClientFileTransferMgr.Get(hotline.FileDownload))
			require.Empty(t, cc.ClientFileTransferMgr.Get(hotline.FolderDownload))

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
	parent := hotline.NewField(hotline.FieldFilePath, hotline.EncodeFilePath("Public"))
	list := hotline.NewTransaction(hotline.TranGetFileNameList, cc.ID, parent)
	reply := HandleGetFileNameList(cc, &list)
	require.Len(t, reply[0].Fields, 2)
	var box hotline.FileNameWithInfo
	_, err := box.Write(reply[0].Fields[1].Data)
	require.NoError(t, err)
	require.Equal(t, "Team DROP BOX", string(box.Name))
	require.Zero(t, box.FileSize, "the parent listing must not disclose the item count")

	file := hotline.NewTransaction(hotline.TranDownloadFile, cc.ID, parent,
		hotline.NewField(hotline.FieldFileName, []byte("Drop Box instructions.txt")))
	require.Zero(t, HandleDownloadFile(cc, &file)[0].ErrorCode)

	folder := hotline.NewTransaction(hotline.TranDownloadFldr, cc.ID, hotline.NewField(hotline.FieldFileName, []byte("Public")))
	reply = HandleDownloadFolder(cc, &folder)
	require.Zero(t, reply[0].ErrorCode)
	require.Equal(t, []byte{0, 1}, reply[0].GetField(hotline.FieldFolderItemCount).Data)
	require.Equal(t, []byte{0, 0, 0, 2}, reply[0].GetField(hotline.FieldTransferSize).Data)

	dest := hotline.NewField(hotline.FieldFilePath, hotline.EncodeFilePath("Public/Team DROP BOX"))
	name := hotline.NewField(hotline.FieldFileName, []byte("deposit"))
	size := hotline.NewField(hotline.FieldTransferSize, []byte{0, 0, 0, 1})
	upload := hotline.NewTransaction(hotline.TranUploadFile, cc.ID, dest, name, size)
	require.Zero(t, HandleUploadFile(cc, &upload)[0].ErrorCode)
	upload = hotline.NewTransaction(hotline.TranUploadFldr, cc.ID, dest, name, size, hotline.NewField(hotline.FieldFolderItemCount, []byte{0, 1}))
	require.Zero(t, HandleUploadFolder(cc, &upload)[0].ErrorCode)
}

// dropBoxManager is a client that may rename, move, delete, alias and comment on files, but may
// not view Drop Boxes.
func dropBoxManager(t *testing.T) *hotline.ClientConn {
	t.Helper()
	cc := dropBoxClient(t)
	for _, bit := range []int{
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
	public := hotline.NewField(hotline.FieldFilePath, hotline.EncodeFilePath("Public"))
	box := hotline.NewField(hotline.FieldFilePath, hotline.EncodeFilePath("Public/Team DROP BOX"))
	nested := hotline.NewField(hotline.FieldFilePath, hotline.EncodeFilePath("Public/Team DROP BOX/private"))
	boxName := hotline.NewField(hotline.FieldFileName, []byte("Team DROP BOX"))
	doc := hotline.NewField(hotline.FieldFileName, []byte("doc.txt"))
	newName := hotline.NewField(hotline.FieldFileNewName, []byte("Open"))
	toPublic := hotline.NewField(hotline.FieldFileNewPath, hotline.EncodeFilePath("Public"))
	comment := hotline.NewField(hotline.FieldFileComment, []byte("hi"))

	for _, tc := range []struct {
		name    string
		handler hotline.HandlerFunc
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
			tr := hotline.NewTransaction(tc.kind, cc.ID, tc.fields...)
			res := tc.handler(cc, &tr)
			require.NotEmpty(t, res)
			reply := res[len(res)-1]
			require.NotZero(t, reply.ErrorCode)
			require.Equal(t, ErrMsgNotAllowedViewDropBoxes, string(reply.GetField(hotline.FieldError).Data))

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
	public := hotline.NewField(hotline.FieldFilePath, hotline.EncodeFilePath("Public"))
	instructions := hotline.NewField(hotline.FieldFileName, []byte("Drop Box instructions.txt"))

	t.Run("rename a public file that mentions a Drop Box", func(t *testing.T) {
		cc := dropBoxManager(t)
		tr := hotline.NewTransaction(hotline.TranSetFileInfo, cc.ID, public, instructions,
			hotline.NewField(hotline.FieldFileNewName, []byte("Read me.txt")))
		require.Zero(t, HandleSetFileInfo(cc, &tr)[0].ErrorCode)
		_, err := cc.Server.FS.Stat("Files/Public/Read me.txt")
		require.NoError(t, err)
	})

	t.Run("move a public file into the Drop Box", func(t *testing.T) {
		cc := dropBoxManager(t)
		tr := hotline.NewTransaction(hotline.TranMoveFile, cc.ID, public, instructions,
			hotline.NewField(hotline.FieldFileNewPath, hotline.EncodeFilePath("Public/Team DROP BOX")))
		require.Zero(t, HandleMoveFile(cc, &tr)[0].ErrorCode)
		_, err := cc.Server.FS.Stat("Files/Public/Team DROP BOX/Drop Box instructions.txt")
		require.NoError(t, err)
	})

	t.Run("delete a public file that mentions a Drop Box", func(t *testing.T) {
		cc := dropBoxManager(t)
		tr := hotline.NewTransaction(hotline.TranDeleteFile, cc.ID, public, instructions)
		require.Zero(t, HandleDeleteFile(cc, &tr)[0].ErrorCode)
	})

	t.Run("View Drop Boxes allows renaming the Drop Box", func(t *testing.T) {
		cc := dropBoxManager(t)
		cc.Account.Access.Set(hotline.AccessViewDropBoxes)
		tr := hotline.NewTransaction(hotline.TranSetFileInfo, cc.ID, public,
			hotline.NewField(hotline.FieldFileName, []byte("Team DROP BOX")),
			hotline.NewField(hotline.FieldFileNewName, []byte("Open")))
		require.Zero(t, HandleSetFileInfo(cc, &tr)[0].ErrorCode)
	})
}
