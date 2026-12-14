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
