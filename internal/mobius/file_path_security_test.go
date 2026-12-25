package mobius

import (
	"encoding/binary"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/charmap"
)

// rawFilePath encodes each item verbatim, so a single item may contain separators.
func rawFilePath(items ...string) []byte {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(items)))
	for _, item := range items {
		b = append(b, 0, 0, byte(len(item)))
		b = append(b, item...)
	}
	return b
}

// fileSecurityClient returns a client with every file permission except UploadAnywhere and
// ViewDropBoxes, over an in-memory library.
func fileSecurityClient(t *testing.T) (*ClientConn, *MemFileStore) {
	t.Helper()
	store := NewMemFileStore()
	require.NoError(t, store.WriteFile("Files/Public/Team Drop Box/doc.txt", []byte("secret"), 0644))
	require.NoError(t, store.WriteFile("Files/Public/readme.txt", []byte("hello"), 0644))
	require.NoError(t, store.Mkdir("Files/Public/Uploads", 0755))

	account := &Account{Login: "user"}
	for _, bit := range []hotline.Access{
		hotline.AccessDeleteFile, hotline.AccessUploadFile, hotline.AccessDownloadFile,
		hotline.AccessRenameFile, hotline.AccessMoveFile, hotline.AccessCreateFolder,
		hotline.AccessDeleteFolder, hotline.AccessRenameFolder, hotline.AccessMoveFolder,
		hotline.AccessSetFileComment, hotline.AccessSetFolderComment, hotline.AccessMakeAlias,
		hotline.AccessUploadFolder, hotline.AccessDownloadFolder,
	} {
		account.Access.Set(bit)
	}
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
	}, store
}

func TestReadPathRejectsMultiComponentNames(t *testing.T) {
	decoder := charmap.Macintosh.NewDecoder()
	for _, tc := range []struct {
		name     string
		filePath []byte
		fileName string
	}{
		{"parent file name", nil, ".."},
		{"dot file name", nil, "."},
		{"parent in file name", nil, "Drop Box/../doc.txt"},
		{"backslash in file name", nil, `..\Users\admin.yaml`},
		{"NUL in file name", nil, "a\x00b"},
		{"parent path item", rawFilePath(".."), "x"},
		{"empty path item", rawFilePath(""), "x"},
		{"slash in path item", rawFilePath("Public/upload/.."), "x"},
		{"backslash in path item", rawFilePath(`upload\..\..`), "x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ReadPath("Files", tc.filePath, []byte(tc.fileName), decoder)
			assert.ErrorIs(t, err, ErrInvalidPath)
		})
	}

	got, err := ReadPath("Files", rawFilePath("Public", "Uploads"), []byte("new.txt"), decoder)
	require.NoError(t, err)
	assert.Equal(t, "Files/Public/Uploads/new.txt", got)

	got, err = ReadPath("Files", rawFilePath("Public"), nil, decoder)
	require.NoError(t, err)
	assert.Equal(t, "Files/Public", got, "an empty name still refers to the folder itself")

	_, err = ReadItemPath("Files", rawFilePath("Public"), nil, decoder)
	assert.ErrorIs(t, err, ErrInvalidPath)
}

// Without UploadAnywhere, uploads must land in an upload or Drop Box folder. A path item that
// names one but resolves elsewhere must not pass the check.
func TestUploadRestrictionCannotBeBypassed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler HandlerFunc
		kind    hotline.TranType
		extra   []hotline.Field
	}{
		{"file", HandleUploadFile, hotline.TranUploadFile, nil},
		{"folder", HandleUploadFolder, hotline.TranUploadFldr, []hotline.Field{
			hotline.NewField(hotline.FieldFolderItemCount, []byte{0, 1}),
			hotline.NewField(hotline.FieldTransferSize, []byte{0, 0, 0, 1}),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upload := func(filePath []byte) Transaction {
				cc, _ := fileSecurityClient(t)
				fields := append([]hotline.Field{
					hotline.NewField(hotline.FieldFileName, []byte("evil")),
					hotline.NewField(hotline.FieldFilePath, filePath),
				}, tc.extra...)
				tr := NewTransaction(tc.kind, cc.ID, fields...)
				reply := tc.handler(cc, &tr)
				require.Len(t, reply, 1)
				return reply[0]
			}

			for _, bypass := range [][]byte{
				rawFilePath("Public/upload/.."),
				rawFilePath("upload/.."),
				rawFilePath(`Public\upload\..`),
				rawFilePath("Public", "Drop Box/.."),
			} {
				assert.NotZero(t, upload(bypass).ErrorCode, "%q", bypass)
			}
			assert.Zero(t, upload(rawFilePath("Public", "Uploads")).ErrorCode)
		})
	}
}

// A rename must not move an item: a file name with separators named a different folder from
// the one the new name was joined to, which let RenameFile move files out of a Drop Box.
func TestRenameCannotMoveItems(t *testing.T) {
	for _, fileName := range []string{"Team Drop Box/doc.txt", `Team Drop Box\doc.txt`, "../Public/readme.txt"} {
		t.Run(fileName, func(t *testing.T) {
			cc, store := fileSecurityClient(t)
			tr := NewTransaction(hotline.TranSetFileInfo, cc.ID,
				hotline.NewField(hotline.FieldFilePath, rawFilePath("Public")),
				hotline.NewField(hotline.FieldFileName, []byte(fileName)),
				hotline.NewField(hotline.FieldFileNewName, []byte("stolen.txt")),
			)
			reply := HandleSetFileInfo(cc, &tr)
			require.Len(t, reply, 1)
			assert.NotZero(t, reply[0].ErrorCode)

			_, err := store.Stat("Files/Public/Team Drop Box/doc.txt")
			assert.NoError(t, err)
			_, err = store.Stat("Files/Public/stolen.txt")
			assert.Error(t, err)
		})
	}
}

// A request for one item that omits its name must not act on the file root.
func TestItemRequestsRequireAName(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler HandlerFunc
		kind    hotline.TranType
		fields  []hotline.Field
	}{
		{"delete", HandleDeleteFile, hotline.TranDeleteFile, nil},
		{"comment", HandleSetFileInfo, hotline.TranSetFileInfo, []hotline.Field{hotline.NewField(hotline.FieldFileComment, []byte("x"))}},
		{"rename", HandleSetFileInfo, hotline.TranSetFileInfo, []hotline.Field{hotline.NewField(hotline.FieldFileNewName, []byte("x"))}},
		{"move", HandleMoveFile, hotline.TranMoveFile, []hotline.Field{hotline.NewField(hotline.FieldFileNewPath, rawFilePath("Public"))}},
		{"alias", HandleMakeAlias, hotline.TranMakeFileAlias, []hotline.Field{hotline.NewField(hotline.FieldFileNewPath, rawFilePath("Public"))}},
		{"info", HandleGetFileInfo, hotline.TranGetFileInfo, nil},
		{"new folder", HandleNewFolder, hotline.TranNewFolder, nil},
		{"upload", HandleUploadFile, hotline.TranUploadFile, []hotline.Field{hotline.NewField(hotline.FieldFilePath, rawFilePath("Public", "Uploads"))}},
		{"download", HandleDownloadFile, hotline.TranDownloadFile, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc, store := fileSecurityClient(t)
			tr := NewTransaction(tc.kind, cc.ID, tc.fields...)
			reply := tc.handler(cc, &tr)
			require.Len(t, reply, 1)
			assert.NotZero(t, reply[0].ErrorCode)

			_, err := store.Stat("Files/Public/readme.txt")
			assert.NoError(t, err, "the library must be intact")
			_, err = store.Stat(".info_Files")
			assert.Error(t, err, "nothing may be written beside the file root")
		})
	}
}

func TestNewFolderRejectsMultiComponentNames(t *testing.T) {
	for _, name := range []string{"..", "a/../b", `..\escape`, "Public/Team Drop Box/../new"} {
		t.Run(name, func(t *testing.T) {
			cc, store := fileSecurityClient(t)
			tr := NewTransaction(hotline.TranNewFolder, cc.ID,
				hotline.NewField(hotline.FieldFileName, []byte(name)))
			reply := HandleNewFolder(cc, &tr)
			require.Len(t, reply, 1)
			assert.NotZero(t, reply[0].ErrorCode)
			_, err := store.Stat("Files/Public/Team Drop Box/new")
			assert.Error(t, err)
		})
	}

	// A slash is part of the name, not a way into another folder.
	cc, store := fileSecurityClient(t)
	req := NewTransaction(hotline.TranNewFolder, cc.ID,
		hotline.NewField(hotline.FieldFileName, []byte("Public/Team Drop Box/new")))
	require.Zero(t, HandleNewFolder(cc, &req)[0].ErrorCode)
	_, err := store.Stat("Files/Public/Team Drop Box/new")
	assert.Error(t, err)
	_, err = store.Stat("Files/" + localNames.Replace("Public/Team Drop Box/new"))
	assert.NoError(t, err)

	cc, store = fileSecurityClient(t)
	tr := NewTransaction(hotline.TranNewFolder, cc.ID,
		hotline.NewField(hotline.FieldFilePath, rawFilePath("Public")),
		hotline.NewField(hotline.FieldFileName, []byte("New Folder")))
	reply := HandleNewFolder(cc, &tr)
	require.Len(t, reply, 1)
	assert.Zero(t, reply[0].ErrorCode)
	info, err := store.Stat("Files/Public/New Folder")
	require.NoError(t, err)
	assert.True(t, info.IsDir())
}
