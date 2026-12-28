package mobius

import (
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Behaviour measured on Hotline Server 1.9.1 and 1.2.3 on 2026-12-25.

// News files written by earlier versions chained every article of a category together. Loading
// one links the articles as 1.9.1 does, from their parents alone.
func TestNewsLinksRepairedOnLoad(t *testing.T) {
	tn := newsThread(t)
	want := newsLinks(tn)
	articles := tn.NewsItem([]string{"Thread"}).Articles
	for id := uint32(1); id <= 5; id++ {
		a := articles[id]
		a.PrevArt, a.NextArt, a.FirstChildArt = [4]byte{}, [4]byte{}, [4]byte{}
		binary.BigEndian.PutUint32(a.PrevArt[:], id-1)
		if id < 5 {
			binary.BigEndian.PutUint32(a.NextArt[:], id+1)
		}
	}
	require.NoError(t, tn.writeFile())
	require.NotEqual(t, want, newsLinks(tn))

	require.NoError(t, tn.Reload())
	assert.Equal(t, want, newsLinks(tn))
	assert.Equal(t, [4]uint32{1, 4, 0, 5}, newsLinks(tn)[3], "a reply's neighbours are the other replies to its parent")
}

func TestUpdateUserWithoutOldLoginNeverReplacesAnAccount(t *testing.T) {
	cc := fieldValidationClient(t)
	var access hotline.AccessBitmap
	access.Set(hotline.AccessDownloadFile)
	require.NoError(t, cc.Server.AccountManager.Create(*NewAccount("taken", "Keep me", "original", access)))

	req := NewTransaction(hotline.TranUpdateUser, cc.ID, accountSubfields(t,
		hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("taken"))),
		hotline.NewField(hotline.FieldUserName, []byte("Replaced")),
		hotline.NewField(hotline.FieldUserPassword, []byte("new")),
		hotline.NewField(hotline.FieldUserAccess, make([]byte, 8)),
	))
	replies := HandleUpdateUser(cc, &req)

	require.Len(t, replies, 2)
	assert.Equal(t, hotline.TranServerMsg, replies[0].Type)
	assert.Equal(t, cc.ID, replies[0].ClientID)
	assert.Equal(t, "Cannot create account \xd2taken\xd3 because there is already an account with that login.", string(replies[0].Field(hotline.FieldData).Data))
	assert.Equal(t, []byte{0, 1}, replies[0].Field(hotline.FieldChatOptions).Data)
	assert.True(t, replies[1].IsReply)
	assert.Zero(t, replies[1].ErrorCode)

	account := cc.Server.AccountManager.Get("taken")
	assert.Equal(t, "Keep me", account.Name)
	assert.Equal(t, access, account.Access)
}

func TestUploadFolderResumeOption(t *testing.T) {
	for _, tc := range []struct {
		name    string
		exists  bool
		options []byte
		want    string
	}{
		{"new folder", false, nil, ""},
		{"existing folder", true, nil, "Cannot accept upload because there is already a folder named \xd2Stuff\xd3. Try choosing a different name."},
		{"existing folder, option 2", true, []byte{0, 2}, "Cannot accept upload because there is already a folder named \xd2Stuff\xd3. Try choosing a different name."},
		{"resume existing folder", true, []byte{0, 1}, ""},
		{"resume missing folder", false, []byte{0, 1}, "Cannot resume upload of the folder \xd2Stuff\xd3 because it does not exist."},
		{"resume existing folder, one byte", true, []byte{1}, ""},
		{"resume existing folder, four bytes", true, []byte{0, 0, 0, 1}, ""},
		{"resume missing folder, four bytes", false, []byte{0, 0, 0, 1}, "Cannot resume upload of the folder \xd2Stuff\xd3 because it does not exist."},
		{"existing folder, option 2 in four bytes", true, []byte{0, 0, 0, 2}, "Cannot accept upload because there is already a folder named \xd2Stuff\xd3. Try choosing a different name."},
		{"existing folder, option of three bytes", true, []byte{0, 0, 1}, "Cannot accept upload because there is already a folder named \xd2Stuff\xd3. Try choosing a different name."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := fieldValidationClient(t)
			if tc.exists {
				require.NoError(t, os.Mkdir(filepath.Join(cc.Server.Config.FileRoot, "Stuff"), 0755))
			}
			fields := []hotline.Field{
				hotline.NewField(hotline.FieldFileName, []byte("Stuff")),
				hotline.NewField(hotline.FieldTransferSize, []byte{0, 0, 0, 10}),
				hotline.NewField(hotline.FieldFolderItemCount, []byte{0, 1}),
			}
			if tc.options != nil {
				fields = append(fields, hotline.NewField(hotline.FieldFileTransferOptions, tc.options))
			}
			req := NewTransaction(hotline.TranUploadFldr, cc.ID, fields...)
			replies := HandleUploadFolder(cc, &req)
			require.Len(t, replies, 1)
			if tc.want == "" {
				assert.Zero(t, replies[0].ErrorCode)
				assert.Len(t, replies[0].Field(hotline.FieldRefNum).Data, 4)
				return
			}
			assert.Equal(t, uint32(1), replies[0].ErrorCode)
			assert.Equal(t, tc.want, string(replies[0].Field(hotline.FieldData).Data)+string(replies[0].Field(hotline.FieldError).Data))
		})
	}
}

// Only option 2 asks for a preview, and the file size is that of the whole file.
func TestDownloadFileOptionsAndFileSize(t *testing.T) {
	for _, tc := range []struct {
		name     string
		options  []byte
		transfer uint32
	}{
		{"no option", nil, 3000 + 500},
		{"option 1", []byte{0, 1}, 3000 + 500},
		{"preview", []byte{0, 2}, 3000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := fieldValidationClient(t)
			root := cc.Server.Config.FileRoot
			require.NoError(t, os.WriteFile(filepath.Join(root, "two.bin"), make([]byte, 3000), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(root, ".rsrc_two.bin"), make([]byte, 500), 0644))
			fields := []hotline.Field{hotline.NewField(hotline.FieldFileName, []byte("two.bin"))}
			if tc.options != nil {
				fields = append(fields, hotline.NewField(hotline.FieldFileTransferOptions, tc.options))
			}
			req := NewTransaction(hotline.TranDownloadFile, cc.ID, fields...)
			replies := HandleDownloadFile(cc, &req)
			require.Len(t, replies, 1)
			require.Zero(t, replies[0].ErrorCode)
			size := fieldNumber(replies[0].Field(hotline.FieldTransferSize).Data)
			if tc.transfer == 3000 {
				assert.Equal(t, uint32(3000), size)
			} else {
				assert.Greater(t, size, tc.transfer, "a flattened file with both forks")
			}
			assert.Equal(t, uint32(3500), fieldNumber(replies[0].Field(hotline.FieldFileSize).Data))
		})
	}
}

func TestE2E_FirstRequestMustBeALogin(t *testing.T) {
	s := startE2EServer(t)
	conn, err := net.Dial("tcp", s.addr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))

	_, err = conn.Write([]byte(hotline.ClientHandshake))
	require.NoError(t, err)
	handshake := make([]byte, 8)
	_, err = io.ReadFull(conn, handshake)
	require.NoError(t, err)

	request := hotline.NewTransaction(hotline.TranGetUserNameList)
	request.ID = 1
	b, err := request.MarshalBinary()
	require.NoError(t, err)
	_, err = conn.Write(b)
	require.NoError(t, err)

	rest, err := io.ReadAll(conn)
	require.NoError(t, err, "the server hangs up")
	assert.Empty(t, rest, "nothing is sent to a connection that has not logged in")
	assert.Empty(t, s.srv.ClientMgr.List())
}

func TestFolderHasNoCreator(t *testing.T) {
	cc := fieldValidationClient(t)
	require.NoError(t, os.Mkdir(filepath.Join(cc.Server.Config.FileRoot, "Stuff"), 0755))
	req := NewTransaction(hotline.TranGetFileInfo, cc.ID, hotline.NewField(hotline.FieldFileName, []byte("Stuff")))
	replies := HandleGetFileInfo(cc, &req)
	require.Len(t, replies, 1)
	require.Zero(t, replies[0].ErrorCode)
	assert.Equal(t, "n/a", string(replies[0].Field(hotline.FieldFileCreatorString).Data))
}
