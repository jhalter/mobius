package mobius

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Behaviour measured on Hotline Server 1.9.1 and 1.2.3 on 2026-12-26 with hlcheck
// (github.com/jhalter/hotline-compatability-check). Each test names the suite and step.

// login › login-admin-in-capitals: ADMIN logs in to admin.
func TestE2E_LoginInAnyCase(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2ENamed(t, s.addr, "alice", strings.ToUpper(e2eAdminLogin), e2eAdminPass)
	assert.Equal(t, []string{"alice"}, userNames(t, c))
	require.Len(t, s.srv.ClientMgr.List(), 1)
	assert.Equal(t, e2eAdminLogin, s.srv.ClientMgr.List()[0].GetAccount().Login, "the session has the login as the account is kept")
}

// login › a refused login: the others were told that user 0 had left. A connection whose login
// is refused never became a user, so nobody is told anything.
func TestE2E_RefusedLoginIsNotAnnounced(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	before := alice.received()

	_, err := hotline.Dial(t.Context(), s.addr, hotline.Config{Login: e2eAdminLogin, Password: "wrong", Logger: NewTestLogger()})
	require.Error(t, err)
	time.Sleep(200 * time.Millisecond) // for the refused connection to be closed
	assert.Equal(t, before, alice.received())
}

// agree › a second Agreed: 1.9.1 answers "Unknown transaction type!" and changes nothing.
// Mobius took the new name and announced the user again.
func TestE2E_SecondAgreedIsRefused(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	waiting := connectWaiting(t, s)
	require.False(t, isError(waiting.roundTrip(newReq(hotline.TranAgreed, hotline.NewField(hotline.FieldUserName, []byte("bob"))))))
	alice.waitFor(hotline.TranNotifyChangeUser)
	before := alice.received()

	requireError(t, ErrMsgUnknownTransaction, waiting.roundTrip(newReq(hotline.TranAgreed, hotline.NewField(hotline.FieldUserName, []byte("mallory")))))
	assert.Equal(t, []string{"alice", "bob"}, userNames(t, alice))
	assert.Equal(t, before, alice.received(), "nobody is told of a user who was already there")
}

// kick › get-client-info-while-the-guest-downloads: 1.9.1 lists a download whose bytes have all
// been sent, at 100%, until the client closes the transfer's connection. Mobius dropped it from
// the list as soon as the last byte was written.
func TestE2E_SentDownloadIsListedUntilItsConnectionCloses(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	id := findUserID(t, c.roundTrip(newReq(hotline.TranGetUserNameList)), "bob")
	require.NoError(t, os.WriteFile(filepath.Join(s.cfgDir, "Files", "small.txt"), bytes.Repeat([]byte("x"), 64<<10), 0o644))

	reply := c.roundTrip(newReq(hotline.TranDownloadFile, hotline.NewField(hotline.FieldFileName, []byte("small.txt"))))
	require.False(t, isError(reply))
	conn, err := net.Dial("tcp", s.xferAddr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.Write(htxfHeader([4]byte(reply.Field(hotline.FieldRefNum).Data), 0))
	require.NoError(t, err)
	size := binary.BigEndian.Uint32(reply.Field(hotline.FieldTransferSize).Data)
	_, err = io.ReadFull(conn, make([]byte, size)) // the whole file has arrived
	require.NoError(t, err)

	info := c.roundTrip(newReq(hotline.TranGetClientInfoText, hotline.NewField(hotline.FieldUserID, id.Bytes())))
	text := string(info.Field(hotline.FieldData).Data)
	assert.Contains(t, text, "File Downloads ---------\r\rsmall.txt             100% 64K\r")
	assert.True(t, strings.HasSuffix(text, "Waiting Downloads -------\r\rNone.\r"), "the text ends with one return")
	assert.False(t, strings.HasSuffix(text, "\r\r"))
}

// filerights › rename with only the case changed: 1.9.1 renames "Read Me 2" to "READ ME 2".
// On a filesystem that ignores case Mobius found the new name taken, by the item itself.
func TestRenameThatOnlyChangesCase(t *testing.T) {
	for _, isDir := range []bool{false, true} {
		root := t.TempDir()
		if isDir {
			require.NoError(t, os.Mkdir(filepath.Join(root, "Read Me 2"), 0o755))
		} else {
			require.NoError(t, os.WriteFile(filepath.Join(root, "Read Me 2"), []byte("text"), 0o644))
		}
		require.NoError(t, os.WriteFile(filepath.Join(root, "other"), []byte("other"), 0o644))
		cc := newRenameTestClient(t, root, "macintosh")

		req := NewTransaction(hotline.TranSetFileInfo, cc.ID,
			hotline.NewField(hotline.FieldFileName, []byte("Read Me 2")),
			hotline.NewField(hotline.FieldFileNewName, []byte("READ ME 2")))
		replies := HandleSetFileInfo(cc, &req)
		require.Len(t, replies, 1)
		assert.Zero(t, replies[0].ErrorCode, string(replies[0].Field(hotline.FieldError).Data))
		var names []string
		entries, err := os.ReadDir(root)
		require.NoError(t, err)
		for _, e := range entries {
			names = append(names, e.Name())
		}
		assert.Equal(t, []string{"READ ME 2", "other"}, names)

		// A name that another item has is still refused, in any case.
		req = NewTransaction(hotline.TranSetFileInfo, cc.ID,
			hotline.NewField(hotline.FieldFileName, []byte("READ ME 2")),
			hotline.NewField(hotline.FieldFileNewName, []byte("other")))
		replies = HandleSetFileInfo(cc, &req)
		require.Len(t, replies, 1)
		assert.NotZero(t, replies[0].ErrorCode)
	}
}

// The texts 1.9.1 answers with where Mobius had its own. The suite and step are beside each.
func TestOriginalWordingOfRefusals(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "Folder A"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(root, "Uploads"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "Read Me"), []byte("text"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "Picture"), []byte("pict"), 0o644))
	cc := newRenameTestClient(t, root, "macintosh")
	cc.Account.Access = hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255}
	cc.ClientFileTransferMgr = NewClientFileTransferMgr()
	cc.Server.FileTransferMgr = NewMemFileTransferMgr()
	name := func(id hotline.FieldType, s string) hotline.Field { return hotline.NewField(id, []byte(s)) }
	at := func(id hotline.FieldType, items ...string) hotline.Field {
		return hotline.NewField(id, rawFilePath(items...))
	}
	size := hotline.NewField(hotline.FieldTransferSize, []byte{0, 0, 0, 1})
	one := hotline.NewField(hotline.FieldFolderItemCount, []byte{0, 1})
	resume := hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 1})

	for step, tc := range map[string]struct {
		handler HandlerFunc
		kind    hotline.TranType
		fields  []hotline.Field
		want    string
	}{
		"filemoves › new folder inside a file": {HandleNewFolder, hotline.TranNewFolder,
			[]hotline.Field{name(hotline.FieldFileName, "x"), at(hotline.FieldFilePath, "Read Me")},
			"Cannot create folder \xd2x\xd3 because the enclosing folder could not be found."},
		"filemoves › move into a file": {HandleMoveFile, hotline.TranMoveFile,
			[]hotline.Field{name(hotline.FieldFileName, "Read Me"), at(hotline.FieldFileNewPath, "Picture")},
			"Cannot move \xd2Read Me\xd3 because the destination folder could not be found."},
		"uploads › upload with an empty name": {HandleUploadFile, hotline.TranUploadFile,
			[]hotline.Field{name(hotline.FieldFileName, ""), size},
			"Cannot accept upload because there is already a file named \xd2\xd3. Try choosing a different name."},
		"folderups › upload a folder with an empty name": {HandleUploadFolder, hotline.TranUploadFldr,
			[]hotline.Field{name(hotline.FieldFileName, ""), one, size},
			"Cannot accept upload because there is already a folder named \xd2\xd3. Try choosing a different name."},
		"uploads › resume an upload of a folder": {HandleUploadFile, hotline.TranUploadFile,
			[]hotline.Field{name(hotline.FieldFileName, "Folder A"), resume},
			"Cannot resume upload of the file \xd2Folder A\xd3 because it does not exist."},
		"uploads › upload into a file": {HandleUploadFile, hotline.TranUploadFile,
			[]hotline.Field{name(hotline.FieldFileName, "new.txt"), at(hotline.FieldFilePath, "Read Me"), size},
			"Cannot accept upload of the file \xd2new.txt\xd3 because the specified folder could not be found."},
		"folderups › resume a folder upload onto a file": {HandleUploadFolder, hotline.TranUploadFldr,
			[]hotline.Field{name(hotline.FieldFileName, "Read Me"), one, size, resume},
			"Cannot resume upload of the folder \xd2Read Me\xd3 because it does not exist."},
		"chat › join with no chat ID": {HandleJoinChat, hotline.TranJoinChat, nil,
			"Cannot join private chat because it has been closed already."},
		"news2 › delete an article with no path": {HandleDelNewsArt, hotline.TranDelNewsArt,
			[]hotline.Field{hotline.NewField(hotline.FieldNewsArtID, []byte{0, 0, 0, 1})},
			"Cannot delete article because the specified category could not be found."},
	} {
		t.Run(step, func(t *testing.T) {
			before := snapshot(t, root)
			req := NewTransaction(tc.kind, cc.ID, tc.fields...)
			replies := tc.handler(cc, &req)
			require.Len(t, replies, 1)
			assert.NotZero(t, replies[0].ErrorCode)
			assert.Equal(t, tc.want, string(replies[0].Field(hotline.FieldError).Data))
			assert.Equal(t, before, snapshot(t, root), "a refused request changed files")
		})
	}
}
