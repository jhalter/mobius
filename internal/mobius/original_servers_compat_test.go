package mobius

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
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
	"golang.org/x/crypto/bcrypt"
)

// Behaviour measured on Hotline Server 1.9.1 and 1.2.3 on 2026-12-26. Each test names the area
// and what was measured.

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
	size := fieldNumber(reply.Field(hotline.FieldTransferSize).Data)
	_, err = io.ReadFull(conn, make([]byte, size)) // the whole file has arrived
	require.NoError(t, err)

	info := c.roundTrip(newReq(hotline.TranGetClientInfoText, hotline.NewField(hotline.FieldUserID, id.Bytes())))
	text := string(info.Field(hotline.FieldData).Data)
	assert.Contains(t, text, "File Downloads ---------\r\rsmall.txt             100% 64K\r")
	assert.True(t, strings.HasSuffix(text, "Waiting Downloads -------\r\rNone.\r"), "the text ends with one return")
	assert.False(t, strings.HasSuffix(text, "\r\r"))

	// Once the client has closed the transfer's connection, the download is listed no longer.
	require.NoError(t, conn.Close())
	require.Eventually(t, func() bool {
		info := c.roundTrip(newReq(hotline.TranGetClientInfoText, hotline.NewField(hotline.FieldUserID, id.Bytes())))
		return strings.Contains(string(info.Field(hotline.FieldData).Data), "File Downloads ---------\r\rNone.\r")
	}, time.Second, 20*time.Millisecond, "well before the three seconds the server waits for a client to close")
}

// A file whose upload has not finished is renamed where only the case changes too.
func TestRenameOfAPartialFileThatOnlyChangesCase(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "part.bin"+IncompleteFileSuffix), []byte("half"), 0o644))
	cc := newRenameTestClient(t, root, "macintosh")

	req := NewTransaction(hotline.TranSetFileInfo, cc.ID,
		hotline.NewField(hotline.FieldFileName, []byte("part.bin")),
		hotline.NewField(hotline.FieldFileNewName, []byte("Part.bin")))
	replies := HandleSetFileInfo(cc, &req)
	require.Len(t, replies, 1)
	assert.Zero(t, replies[0].ErrorCode, string(replies[0].Field(hotline.FieldError).Data))
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "Part.bin"+IncompleteFileSuffix, entries[0].Name())
}

// caseSensitiveRoot returns a folder for a test that needs two names differing only in case side
// by side, and skips the test where the filesystem ignores case.
func caseSensitiveRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "probe"), nil, 0o644))
	if _, err := os.Lstat(filepath.Join(root, "PROBE")); err == nil {
		t.Skip("this filesystem ignores case")
	}
	require.NoError(t, os.Remove(filepath.Join(root, "probe")))
	return root
}

// Where the filesystem tells case apart, an alias can lie beside its original under a name that
// differs only in case. Both lead to the same file, and yet they are two items: renaming one to
// the name of the other is refused, as for any name that is taken. It used to replace the other,
// which for the original lost the file and left an alias to itself.
func TestRenameOfAnAliasToTheNameOfItsOriginal(t *testing.T) {
	for name, tt := range map[string]struct{ from, to string }{
		"the alias to the name of its original": {from: "ABC", to: "abc"},
		"the original to the name of its alias": {from: "abc", to: "ABC"},
	} {
		t.Run(name, func(t *testing.T) {
			root := caseSensitiveRoot(t)
			require.NoError(t, os.WriteFile(filepath.Join(root, "abc"), []byte("precious"), 0o644))
			require.NoError(t, os.Symlink(filepath.Join(root, "abc"), filepath.Join(root, "ABC")))
			cc := newRenameTestClient(t, root, "macintosh")

			replies := HandleSetFileInfo(cc, fileReq(cc, hotline.TranSetFileInfo, "", tt.from,
				hotline.NewField(hotline.FieldFileNewName, []byte(tt.to))))

			require.Len(t, replies, 1)
			assert.NotZero(t, replies[0].ErrorCode, "the rename was accepted")
			data, err := os.ReadFile(filepath.Join(root, "abc"))
			require.NoError(t, err)
			assert.Equal(t, "precious", string(data))
			target, err := os.Readlink(filepath.Join(root, "ABC"))
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(root, "abc"), target)
		})
	}
}

// The same goes for two aliases of one item, and for a file that is there under its partial name.
func TestRenameToANameThatDiffersOnlyInCaseAndIsTaken(t *testing.T) {
	root := caseSensitiveRoot(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "original"), []byte("precious"), 0o644))
	require.NoError(t, os.Symlink(filepath.Join(root, "original"), filepath.Join(root, "link")))
	require.NoError(t, os.Symlink(filepath.Join(root, "original"), filepath.Join(root, "LINK")))
	require.NoError(t, os.WriteFile(filepath.Join(root, "part.bin"+IncompleteFileSuffix), []byte("half"), 0o644))
	require.NoError(t, os.Symlink(filepath.Join(root, "part.bin"+IncompleteFileSuffix), filepath.Join(root, "PART.bin"+IncompleteFileSuffix)))
	cc := newRenameTestClient(t, root, "macintosh")
	names := func() (names []string) {
		entries, err := os.ReadDir(root)
		require.NoError(t, err)
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}
	before := names()

	for from, to := range map[string]string{"link": "LINK", "LINK": "link", "part.bin": "PART.bin", "PART.bin": "part.bin"} {
		replies := HandleSetFileInfo(cc, fileReq(cc, hotline.TranSetFileInfo, "", from,
			hotline.NewField(hotline.FieldFileNewName, []byte(to))))
		require.Len(t, replies, 1)
		assert.NotZero(t, replies[0].ErrorCode, "the rename of %q to %q was accepted", from, to)
	}

	assert.Equal(t, before, names())
	data, err := os.ReadFile(filepath.Join(root, "part.bin"+IncompleteFileSuffix))
	require.NoError(t, err)
	assert.Equal(t, "half", string(data))
}

// Where the filesystem ignores case, an item asked for in another case than it has can still be
// given the name it has: there is one item, and nothing is in the way.
func TestRenameToTheCaseTheItemAlreadyHas(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "Read Me"), []byte("text"), 0o644))
	if _, err := os.Lstat(filepath.Join(root, "READ ME")); err != nil {
		t.Skip("this filesystem tells case apart")
	}
	cc := newRenameTestClient(t, root, "macintosh")

	one(t, HandleSetFileInfo(cc, fileReq(cc, hotline.TranSetFileInfo, "", "READ ME",
		hotline.NewField(hotline.FieldFileNewName, []byte("Read Me")))))

	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "Read Me", entries[0].Name())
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

// filemoves › the dead alias: 1.9.1 lists an alias whose item is gone with the type "alis", calls
// it an "Unattached Alias" in its info, and deletes it. Mobius hid it, so nobody could remove it.
func TestDeadAliasIsListedDescribedAndDeleted(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink(filepath.Join(root, "gone"), filepath.Join(root, "Picture")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	cc := newRenameTestClient(t, root, "macintosh")
	picture := hotline.NewField(hotline.FieldFileName, []byte("Picture"))

	req := NewTransaction(hotline.TranGetFileNameList, cc.ID)
	replies := HandleGetFileNameList(cc, &req)
	require.Len(t, replies, 1)
	require.Zero(t, replies[0].ErrorCode)
	require.Len(t, replies[0].Fields, 1)
	// Type, creator, size, reserved, name script, name size, name.
	assert.Equal(t, "alis\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x07Picture", string(replies[0].Fields[0].Data))

	req = NewTransaction(hotline.TranGetFileInfo, cc.ID, picture)
	replies = HandleGetFileInfo(cc, &req)
	require.Len(t, replies, 1)
	require.Zero(t, replies[0].ErrorCode, string(replies[0].Field(hotline.FieldError).Data))
	assert.Equal(t, []hotline.Field{
		hotline.NewField(hotline.FieldFileTypeString, []byte("Unattached Alias")),
		hotline.NewField(hotline.FieldFileCreatorString, []byte("n/a")),
		hotline.NewField(hotline.FieldFileType, []byte("alis")),
		picture,
	}, replies[0].Fields)

	req = NewTransaction(hotline.TranDeleteFile, cc.ID, picture)
	replies = HandleDeleteFile(cc, &req)
	require.Len(t, replies, 1)
	assert.NotZero(t, replies[0].ErrorCode, "deleting takes the right to delete files")
	cc.Account.Access.Set(hotline.AccessDeleteFile)
	replies = HandleDeleteFile(cc, &req)
	require.Len(t, replies, 1)
	assert.Zero(t, replies[0].ErrorCode, string(replies[0].Field(hotline.FieldError).Data))
	_, err := os.Lstat(filepath.Join(root, "Picture"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

// uploads › info of the partial file: 1.9.1 gives the bytes received so far of both forks.
// Mobius looked for the data fork under its final name and gave the resource fork alone.
func TestInfoOfPartialUploadCountsBothForks(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "cut.txt"+IncompleteFileSuffix), make([]byte, 847), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf(RsrcForkNameTemplate, "cut.txt")), make([]byte, 300), 0o644))
	cc := newRenameTestClient(t, root, "macintosh")

	req := NewTransaction(hotline.TranGetFileInfo, cc.ID, hotline.NewField(hotline.FieldFileName, []byte("cut.txt")))
	replies := HandleGetFileInfo(cc, &req)
	require.Len(t, replies, 1)
	require.Zero(t, replies[0].ErrorCode, string(replies[0].Field(hotline.FieldError).Data))
	assert.Equal(t, []byte{0x04, 0x7b}, replies[0].Field(hotline.FieldFileSize).Data, "847 + 300 bytes")
}

// has reports whether t carries a field of the given type, empty or not.
func has(t hotline.Transaction, id hotline.FieldType) bool {
	for _, f := range t.Fields {
		if f.Type == id {
			return true
		}
	}
	return false
}

// users, limits › names with control characters: 1.9.1 shows a "*" for each.
func TestE2E_ControlCharactersInNamesBecomeStars(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2ENamed(t, s.addr, "a\rb\x00c\td\x7f", e2eAdminLogin, e2eAdminPass)
	findUserID(t, c.roundTrip(newReq(hotline.TranGetUserNameList)), "a*b*c*d*")
}

func TestNicknameKeepsOtherBytes(t *testing.T) {
	high := []byte{'a', 0x8e, 0xff, ' ', '~'} // MacRoman letters are not control characters
	assert.Equal(t, high, nickname(high))
	sent := []byte("tab\there")
	assert.Equal(t, "tab*here", string(nickname(sent)))
	assert.Equal(t, "tab\there", string(sent), "the caller's bytes are left alone")
}

// messages › message of 5000 bytes, message with an empty quote field: 1.9.1 delivers the first
// 4,096 bytes, and leaves an empty quote out.
func TestE2E_PrivateMessageIsCutAndAnEmptyQuoteLeftOut(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	bob := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	require.False(t, isError(bob.roundTrip(newReq(hotline.TranGetUserNameList))))
	bobID := findUserID(t, alice.roundTrip(newReq(hotline.TranGetUserNameList)), "bob")

	require.False(t, isError(alice.roundTrip(newReq(hotline.TranSendInstantMsg,
		hotline.NewField(hotline.FieldUserID, bobID.Bytes()),
		hotline.NewField(hotline.FieldData, bytes.Repeat([]byte("m"), 5000)),
		hotline.NewField(hotline.FieldQuotingMsg, []byte{}),
	))))
	msg := bob.waitFor(hotline.TranServerMsg)
	assert.Len(t, msg.Field(hotline.FieldData).Data, 4096)
	assert.False(t, has(msg, hotline.FieldQuotingMsg))
}

// chat › set a 300 byte subject, set an empty subject: 1.9.1 keeps 255 bytes, and tells of an
// empty subject by leaving the field out, in 119 and in the reply to 115.
func TestE2E_ChatSubjectIsCutAndLeftOutWhenEmpty(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	bob := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	require.False(t, isError(bob.roundTrip(newReq(hotline.TranGetUserNameList))))
	bobID := findUserID(t, alice.roundTrip(newReq(hotline.TranGetUserNameList)), "bob")
	invite := alice.roundTrip(newReq(hotline.TranInviteNewChat, hotline.NewField(hotline.FieldUserID, bobID.Bytes())))
	require.False(t, isError(invite))
	chat := hotline.NewField(hotline.FieldChatID, invite.Field(hotline.FieldChatID).Data)

	join := bob.roundTrip(newReq(hotline.TranJoinChat, chat))
	require.False(t, isError(join))
	assert.False(t, has(join, hotline.FieldChatSubject), "a chat without a subject")

	require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranSetChatSubject, chat,
		hotline.NewField(hotline.FieldChatSubject, bytes.Repeat([]byte("s"), 300)))))
	notice := bob.waitFor(hotline.TranNotifyChatSubject)
	assert.Len(t, notice.Field(hotline.FieldChatSubject).Data, 255)

	require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranSetChatSubject, chat,
		hotline.NewField(hotline.FieldChatSubject, []byte{}))))
	assert.False(t, has(bob.waitFor(hotline.TranNotifyChatSubject), hotline.FieldChatSubject))
}

// board › post 8193 bytes: 1.9.1 accepts 8,192 bytes and refuses more.
func TestE2E_BoardPostOverTheLimitIsRefused(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)

	require.False(t, isError(c.roundTrip(newReq(hotline.TranOldPostNews,
		hotline.NewField(hotline.FieldData, bytes.Repeat([]byte("p"), 8192))))))
	refused := c.roundTrip(newReq(hotline.TranOldPostNews,
		hotline.NewField(hotline.FieldData, bytes.Repeat([]byte("q"), 8193))))
	require.True(t, isError(refused))
	assert.Equal(t, "Your news post was not accepted because it was too big.", string(refused.Field(hotline.FieldError).Data))
	board := c.roundTrip(newReq(hotline.TranGetMsgs))
	assert.NotContains(t, string(board.Field(hotline.FieldData).Data), "qqqq")
}

// files › info after the long comment: 1.9.1 keeps the first 200 bytes of a comment.
func TestFileCommentIsCutTo200Bytes(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "Read Me"), []byte("text"), 0o644))
	cc := newRenameTestClient(t, root, "macintosh")
	name := hotline.NewField(hotline.FieldFileName, []byte("Read Me"))

	req := NewTransaction(hotline.TranSetFileInfo, cc.ID, name, hotline.NewField(hotline.FieldFileComment, bytes.Repeat([]byte("c"), 300)))
	replies := HandleSetFileInfo(cc, &req)
	require.Len(t, replies, 1)
	require.Zero(t, replies[0].ErrorCode)
	req = NewTransaction(hotline.TranGetFileInfo, cc.ID, name)
	replies = HandleGetFileInfo(cc, &req)
	require.Len(t, replies, 1)
	assert.Equal(t, strings.Repeat("c", 200), string(replies[0].Field(hotline.FieldFileComment).Data))
}

// accounts › an account without a name: 1.9.1 leaves 102 out of the reply to 352 and of the
// account's record in 348.
func TestEmptyAccountNameIsLeftOut(t *testing.T) {
	record, err := io.ReadAll(NewAccount("nameless", "", "", hotline.AccessBitmap{}))
	require.NoError(t, err)
	assert.Equal(t, []byte{0, 2}, record[:2], "login and access alone")
	record, err = io.ReadAll(NewAccount("named", "Name", "", hotline.AccessBitmap{}))
	require.NoError(t, err)
	assert.Equal(t, []byte{0, 3}, record[:2])
}

// accounts › modify: without an access field: 1.9.1 saves the account with no rights. Mobius kept
// the rights it had.
func TestSetUserWithoutAccessFieldClearsTheRights(t *testing.T) {
	cc := fieldValidationClient(t)
	var access hotline.AccessBitmap
	access.Set(hotline.AccessDownloadFile)
	require.NoError(t, cc.Server.AccountManager.Create(*NewAccount("newbie", "Old Name", "secret", access)))
	login := hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("newbie")))
	keep := hotline.NewField(hotline.FieldUserPassword, []byte{0})

	req := NewTransaction(hotline.TranSetUser, cc.ID, login, keep,
		hotline.NewField(hotline.FieldUserName, []byte("New Name")),
		hotline.NewField(hotline.FieldUserAccess, access[:]))
	replies := HandleSetUser(cc, &req)
	require.NotEmpty(t, replies)
	assert.Equal(t, access, cc.Server.AccountManager.Get("newbie").Access, "the field sent, the rights are as sent")

	req = NewTransaction(hotline.TranSetUser, cc.ID, login, keep, hotline.NewField(hotline.FieldUserName, []byte("New Name")))
	replies = HandleSetUser(cc, &req)
	require.NotEmpty(t, replies)
	account := cc.Server.AccountManager.Get("newbie")
	assert.Equal(t, hotline.AccessBitmap{}, account.Access)
	assert.Equal(t, "New Name", account.Name)
	assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(account.Password), []byte("secret")))
}

// messages › message without options, carrying options 2, 3 and 256, with two user ID fields,
// with empty text: what Hotline Server 1.9.1 delivers.
func TestE2E_PrivateMessageKinds(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	bob := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	carol := connectE2ENamed(t, s.addr, "carol", e2eAdminLogin, e2eAdminPass)
	require.False(t, isError(carol.roundTrip(newReq(hotline.TranGetUserNameList))))
	list := alice.roundTrip(newReq(hotline.TranGetUserNameList))
	toBob := hotline.NewField(hotline.FieldUserID, findUserID(t, list, "bob").Bytes())
	toCarol := hotline.NewField(hotline.FieldUserID, findUserID(t, list, "carol").Bytes())
	aliceID := findUserID(t, list, "alice")
	text := func(s string) hotline.Field { return hotline.NewField(hotline.FieldData, []byte(s)) }
	options := func(b ...byte) hotline.Field { return hotline.NewField(hotline.FieldOptions, b) }

	for _, tc := range []struct {
		name     string
		fields   []hotline.Field
		wantText string
		wantKind []byte
	}{
		{"options 1", []hotline.Field{toBob, text("psst"), options(0, 1)}, "psst", []byte{0, 1}},
		{"no options", []hotline.Field{toBob, text("bare")}, "bare", []byte{0, 0}},
		{"options 1 in four bytes", []hotline.Field{toBob, text("wide"), options(0, 0, 0, 1)}, "wide", []byte{0, 1}},
		{"options 256", []hotline.Field{toBob, text("odd"), options(1, 0)}, "odd", []byte{1, 0}},
		{"options 4", []hotline.Field{toBob, text("my answer"), options(0, 4)}, "my answer", []byte{0, 4}},
		{"options 2", []hotline.Field{toBob, text("ignored"), options(0, 2)}, "alice does not accept private messages.", []byte{0, 2}},
		{"options 3 and no text", []hotline.Field{toBob, options(0, 3)}, "alice does not accept private chats.", []byte{0, 3}},
		{"the last of two user IDs", []hotline.Field{toCarol, toBob, text("to two"), options(0, 1)}, "to two", []byte{0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, isError(alice.roundTrip(newReq(hotline.TranSendInstantMsg, tc.fields...))))
			msg := bob.waitFor(hotline.TranServerMsg)
			// The fields come in the order 1.9.1 sends them.
			assert.Equal(t, []hotline.Field{
				hotline.NewField(hotline.FieldUserID, aliceID.Bytes()),
				hotline.NewField(hotline.FieldUserName, []byte("alice")),
				hotline.NewField(hotline.FieldOptions, tc.wantKind),
				hotline.NewField(hotline.FieldData, []byte(tc.wantText)),
			}, msg.Fields)
		})
	}

	// Nothing is delivered of a message without text.
	for _, fields := range [][]hotline.Field{
		{toBob, text(""), options(0, 1)}, {toBob, options(0, 1)}, {toBob},
		{toBob, options(0, 1), hotline.NewField(hotline.FieldQuotingMsg, []byte("only a quote"))},
	} {
		reply := alice.roundTrip(newReq(hotline.TranSendInstantMsg, fields...))
		require.False(t, isError(reply))
	}
	assert.NotContains(t, bob.received(), hotline.TranServerMsg.String())
	assert.NotContains(t, carol.received(), hotline.TranServerMsg.String())
}

// messages › message from a refuser to a refuser, to one whose automatic answer is empty, and
// after info without the options field.
func TestE2E_RefusalsAndAutomaticAnswers(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	bob := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	require.False(t, isError(bob.roundTrip(newReq(hotline.TranGetUserNameList))))
	toBob := hotline.NewField(hotline.FieldUserID, findUserID(t, alice.roundTrip(newReq(hotline.TranGetUserNameList)), "bob").Bytes())
	info := func(c *e2eClient, fields ...hotline.Field) {
		require.NoError(t, c.client.Send(t.Context(), newReq(hotline.TranSetClientUserInfo, fields...)))
		c.roundTrip(newReq(hotline.TranKeepAlive))
	}
	say := func(fields ...hotline.Field) {
		fields = append(fields, toBob, hotline.NewField(hotline.FieldData, []byte("hello")))
		require.False(t, isError(alice.roundTrip(newReq(hotline.TranSendInstantMsg, fields...))))
	}
	user := hotline.NewField(hotline.FieldOptions, []byte{0, 1})

	// The automatic answer is on and has no text: 1.9.1 answers with its own.
	info(bob, hotline.NewField(hotline.FieldOptions, []byte{0, 4}))
	say(user)
	answer := alice.waitFor(hotline.TranServerMsg)
	assert.Equal(t, "I'm not able to respond right now. Please try later!", string(answer.Field(hotline.FieldData).Data))
	assert.Equal(t, []byte{0, 4}, answer.Field(hotline.FieldOptions).Data)
	bob.waitFor(hotline.TranServerMsg)

	// A message that is no user's message (no options) is delivered and not answered.
	say()
	bob.waitFor(hotline.TranServerMsg)
	assert.NotContains(t, alice.received(), hotline.TranServerMsg.String())

	// A text without the option is no automatic answer.
	info(bob, hotline.NewField(hotline.FieldOptions, []byte{0, 0}), hotline.NewField(hotline.FieldAutomaticResponse, []byte("away")))
	say(user)
	bob.waitFor(hotline.TranServerMsg)
	assert.NotContains(t, alice.received(), hotline.TranServerMsg.String())

	// Bob refuses. One who refuses messages himself is told nothing, and nothing is delivered.
	info(bob, hotline.NewField(hotline.FieldOptions, []byte{0, 1}))
	info(alice, hotline.NewField(hotline.FieldOptions, []byte{0, 1}))
	say(user)
	assert.NotContains(t, alice.received(), hotline.TranServerMsg.String())
	assert.NotContains(t, bob.received(), hotline.TranServerMsg.String())

	// Info without the options field turns the refusal off again.
	info(bob)
	say(user)
	bob.waitFor(hotline.TranServerMsg)
}

// access-chat › say a line without SendChat; chat › lines of a private chat, options in one and
// four bytes, an empty chat ID field.
func TestE2E_ChatAsTheOriginalServers(t *testing.T) {
	s := startE2EServer(t)
	var listener, mute hotline.AccessBitmap
	listener.Set(hotline.AccessSendChat) // may write chat, may not read it
	mute.Set(hotline.AccessReadChat)
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("writer", "Writer", "", listener)))
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("mute", "Mute", "", mute)))
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	writer := connectE2ENamed(t, s.addr, "writer", "writer", "")
	muted := connectE2ENamed(t, s.addr, "mute", "mute", "")
	require.False(t, isError(muted.roundTrip(newReq(hotline.TranGetUserNameList))))
	line := func(s string) hotline.Field { return hotline.NewField(hotline.FieldData, []byte(s)) }

	// Without SendChat: a server message with chat options 1, and no reply.
	require.NoError(t, muted.client.Send(t.Context(), newReq(hotline.TranChatSend, line("may I"))))
	refusal := muted.waitFor(hotline.TranServerMsg)
	assert.Equal(t, []hotline.Field{
		hotline.NewField(hotline.FieldChatOptions, []byte{0, 1}),
		hotline.NewField(hotline.FieldData, []byte("You are not allowed to participate in chat.")),
	}, refusal.Fields)

	// An emote, whatever the width of the option; public chat for an empty chat ID field.
	for _, option := range [][]byte{{1}, {0, 1}, {0, 0, 0, 1}} {
		require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranChatSend, line("waves"),
			hotline.NewField(hotline.FieldChatOptions, option), hotline.NewField(hotline.FieldChatID, []byte{}))))
		emote := muted.waitFor(hotline.TranChatMsg)
		assert.Equal(t, "\r *** alice waves", string(emote.Field(hotline.FieldData).Data))
		alice.waitFor(hotline.TranChatMsg)
	}

	// A private chat's lines do not reach a member who may not read chat.
	invite := alice.roundTrip(newReq(hotline.TranInviteNewChat))
	chat := hotline.NewField(hotline.FieldChatID, invite.Field(hotline.FieldChatID).Data)
	require.False(t, isError(writer.roundTrip(newReq(hotline.TranJoinChat, chat))))
	require.False(t, isError(muted.roundTrip(newReq(hotline.TranJoinChat, chat))))
	require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranChatSend, chat, line("in private"))))
	private := muted.waitFor(hotline.TranChatMsg)
	assert.Contains(t, string(private.Field(hotline.FieldData).Data), "in private")
	alice.waitFor(hotline.TranChatMsg)
	assert.NotContains(t, writer.received(), hotline.TranChatMsg.String())

	// The members are listed in the order they joined, not by user ID.
	bob := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	second := bob.roundTrip(newReq(hotline.TranInviteNewChat))
	join := alice.roundTrip(newReq(hotline.TranJoinChat, hotline.NewField(hotline.FieldChatID, second.Field(hotline.FieldChatID).Data)))
	require.False(t, isError(join))
	var names []string
	for _, f := range join.Fields {
		if f.Type == hotline.FieldUsernameWithInfo {
			var u hotline.User
			require.NoError(t, u.UnmarshalBinary(f.Data))
			names = append(names, u.Name)
		}
	}
	assert.Equal(t, []string{"bob", "alice"}, names)
}

// chat › invite to the chat: several user ID fields, a member, a chat that does not exist.
func TestE2E_InvitationsAsTheOriginalServers(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	bob := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	carol := connectE2ENamed(t, s.addr, "carol", e2eAdminLogin, e2eAdminPass)
	require.False(t, isError(carol.roundTrip(newReq(hotline.TranGetUserNameList))))
	list := alice.roundTrip(newReq(hotline.TranGetUserNameList))
	user := func(name string) hotline.Field {
		return hotline.NewField(hotline.FieldUserID, findUserID(t, list, name).Bytes())
	}

	// Every user named is invited, one named twice only once: 1.9.1 invites them twice.
	invite := alice.roundTrip(newReq(hotline.TranInviteNewChat, user("bob"), user("carol"), user("carol")))
	require.False(t, isError(invite))
	chat := hotline.NewField(hotline.FieldChatID, invite.Field(hotline.FieldChatID).Data)
	bob.waitFor(hotline.TranInviteToChat)
	carol.waitFor(hotline.TranInviteToChat)
	assert.NotContains(t, carol.received(), hotline.TranInviteToChat.String())

	// Nobody is invited to a chat they are in, to a chat that is not there, or without a chat.
	require.False(t, isError(bob.roundTrip(newReq(hotline.TranJoinChat, chat))))
	for _, fields := range [][]hotline.Field{
		{user("bob"), chat},
		{user("alice"), chat},
		{user("carol"), hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0x77, 0x77})},
		{user("carol")},
	} {
		require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranInviteToChat, fields...)))
	}
	for _, c := range []*e2eClient{alice, bob, carol} {
		assert.NotContains(t, c.received(), hotline.TranInviteToChat.String())
	}

	// Of several users, those who are not members are invited.
	require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranInviteToChat, user("bob"), user("carol"), chat)))
	carol.waitFor(hotline.TranInviteToChat)
	assert.NotContains(t, bob.received(), hotline.TranInviteToChat.String())
}

// A request that names a user far more often than any client would invites them once and leaves
// them connected: that many invitations at once would overrun their send queue.
func TestE2E_OneInvitationForAUserNamedOften(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	bob := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	list := alice.roundTrip(newReq(hotline.TranGetUserNameList))

	var fields []hotline.Field
	for range 2000 {
		fields = append(fields, hotline.NewField(hotline.FieldUserID, findUserID(t, list, "bob").Bytes()))
	}
	require.False(t, isError(alice.roundTrip(newReq(hotline.TranInviteNewChat, fields...))))

	var invitations int
	for _, kind := range bob.received() { // bob still answers
		if kind == hotline.TranInviteToChat.String() {
			invitations++
		}
	}
	assert.Equal(t, 1, invitations)
}

// kick › broadcast: 1.9.1 passes it on as 355 with the sender's ID and name to everyone else,
// and sends nothing for an empty text.
func TestE2E_BroadcastIsPassedOnAs355(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	bob := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	require.False(t, isError(bob.roundTrip(newReq(hotline.TranGetUserNameList))))
	aliceID := findUserID(t, alice.roundTrip(newReq(hotline.TranGetUserNameList)), "alice")

	require.False(t, isError(alice.roundTrip(newReq(hotline.TranUserBroadcast, hotline.NewField(hotline.FieldData, []byte("hello all"))))))
	got := bob.waitFor(hotline.TranUserBroadcast)
	assert.Equal(t, []hotline.Field{
		hotline.NewField(hotline.FieldUserID, aliceID.Bytes()),
		hotline.NewField(hotline.FieldUserName, []byte("alice")),
		hotline.NewField(hotline.FieldData, []byte("hello all")),
	}, got.Fields)

	require.False(t, isError(alice.roundTrip(newReq(hotline.TranUserBroadcast, hotline.NewField(hotline.FieldData, bytes.Repeat([]byte("b"), 5000))))))
	long := bob.waitFor(hotline.TranUserBroadcast)
	assert.Len(t, long.Field(hotline.FieldData).Data, 4096)

	require.False(t, isError(alice.roundTrip(newReq(hotline.TranUserBroadcast, hotline.NewField(hotline.FieldData, []byte{})))))
	require.False(t, isError(alice.roundTrip(newReq(hotline.TranUserBroadcast))))
	for _, c := range []*e2eClient{alice, bob} {
		got := c.received()
		assert.NotContains(t, got, hotline.TranUserBroadcast.String())
		assert.NotContains(t, got, hotline.TranServerMsg.String())
	}
}

// A client that logged in without a version is of the 1.2.3 kind, whose own server knows no 355:
// it is sent the broadcast as the server message it can show.
func TestBroadcastToAClientWithoutAVersion(t *testing.T) {
	cc := fieldValidationClient(t)
	cc.Account.Access.Set(hotline.AccessBroadcast)
	cc.Version, cc.SentVersion = 190, true
	cc.arrive()
	old := cc.Server.NewClientConn(nopReadWriteCloser{}, "127.0.0.1:2")
	old.Account = &Account{}
	old.arrive()
	cc.Server.ClientMgr.Add(old)

	req := NewTransaction(hotline.TranUserBroadcast, cc.ID, hotline.NewField(hotline.FieldData, []byte("hello all")))
	var toOld []Transaction
	for _, tr := range HandleUserBroadcast(cc, &req) {
		if tr.ClientID == old.ID && !tr.IsReply {
			toOld = append(toOld, tr)
		}
	}
	require.Len(t, toOld, 1)
	assert.Equal(t, hotline.TranServerMsg, toOld[0].Type)
	assert.Equal(t, "hello all", string(toOld[0].Field(hotline.FieldData).Data))
}

// The original clients send a login in the Macintosh's text encoding. One with an accented letter
// is not UTF-8, which macOS refuses in a file name.
func TestAccountLoginThatIsNotUTF8(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "guest.yaml"), []byte("Login: guest\nName: Guest\nAccess:\n    DownloadFile: true\n"), 0o644))
	am, err := NewYAMLAccountManager(dir)
	require.NoError(t, err)

	login := "caf\x8e" // "café" in Mac Roman
	require.NoError(t, am.Create(*NewAccount(login, "Café", "pw", hotline.AccessBitmap{})))
	assert.FileExists(t, filepath.Join(dir, "café.yaml"))
	require.NotNil(t, am.Get(login))

	// The account is read back under the login as it was sent.
	again, err := NewYAMLAccountManager(dir)
	require.NoError(t, err)
	account := again.Get(login)
	require.NotNil(t, account)
	assert.Equal(t, login, account.Login)

	require.NoError(t, again.Update(*account, "caf\x8e2"))
	assert.FileExists(t, filepath.Join(dir, "café2.yaml"))
	require.NoError(t, again.Delete("caf\x8e2"))
	assert.NoFileExists(t, filepath.Join(dir, "café2.yaml"))
}

// A client that logs in with a version and no name is sent its access after the reply to its 121
// Agreed, and only then are the others told of the user.
func TestE2E_AccessFollowsTheAgreement(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	alice.roundTrip(newReq(hotline.TranGetUserNameList))

	waiting := connectWaiting(t, s)
	assert.NotContains(t, waiting.received(), hotline.TranUserAccess.String())

	require.False(t, isError(waiting.roundTrip(newReq(hotline.TranAgreed,
		hotline.NewField(hotline.FieldUserName, []byte("bob")),
		hotline.NewField(hotline.FieldUserIconID, []byte{0, 128}),
	))))
	waiting.waitFor(hotline.TranUserAccess)
	alice.waitFor(hotline.TranNotifyChangeUser)
}

// A session is told of its access only when it changed, and everybody of the user only when the
// access or the name changed. The reply to 353 comes before the notices.
func TestE2E_AccountSaveTellsOnlyOfWhatChanged(t *testing.T) {
	s := startE2EServer(t)
	var access hotline.AccessBitmap
	access.Set(hotline.AccessReadChat)
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("plain", "Plain", "", access)))
	admin := connectE2ENamed(t, s.addr, "admin", e2eAdminLogin, e2eAdminPass)
	user := connectE2ENamed(t, s.addr, "user", "plain", "")
	user.roundTrip(newReq(hotline.TranGetUserNameList))
	admin.roundTrip(newReq(hotline.TranGetUserNameList))
	// sent returns how many transactions of a type the server has sent the client on its own.
	sent := func(ec *e2eClient, tranType hotline.TranType) (n int) {
		ec.roundTrip(newReq(hotline.TranKeepAlive)) // everything sent before this has arrived
		ec.mu.Lock()
		defer ec.mu.Unlock()
		for _, tr := range ec.incoming {
			if tr.Type == tranType {
				n++
			}
		}
		return n
	}
	access354, change301, adminChange301 := sent(user, hotline.TranUserAccess), sent(user, hotline.TranNotifyChangeUser), sent(admin, hotline.TranNotifyChangeUser)
	tally := func() [3]int {
		return [3]int{
			sent(user, hotline.TranUserAccess) - access354,
			sent(user, hotline.TranNotifyChangeUser) - change301,
			sent(admin, hotline.TranNotifyChangeUser) - adminChange301,
		}
	}

	save := func(name string, access hotline.AccessBitmap) {
		t.Helper()
		require.False(t, isError(admin.roundTrip(newReq(hotline.TranSetUser,
			hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("plain"))),
			hotline.NewField(hotline.FieldUserName, []byte(name)),
			hotline.NewField(hotline.FieldUserPassword, []byte{0}),
			hotline.NewField(hotline.FieldUserAccess, access[:]),
		))))
	}

	save("Plain", access) // the same again
	assert.Equal(t, [3]int{0, 0, 0}, tally())

	save("Renamed", access) // the user goes by the account's name
	assert.Equal(t, [3]int{0, 1, 1}, tally())

	access.Set(hotline.AccessSendChat) // the name stays, and so do the flags
	save("Renamed", access)
	assert.Equal(t, [3]int{1, 2, 2}, tally())

	save("Renamed", access) // and the same again
	assert.Equal(t, [3]int{1, 2, 2}, tally())
}

// When an account is given back the right to any name, its sessions take the names their clients
// last asked for.
func TestE2E_OwnNameComesBackWithTheRight(t *testing.T) {
	s := startE2EServer(t)
	var access hotline.AccessBitmap
	access.Set(hotline.AccessAnyName)
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("named", "Account Name", "", access)))
	admin := connectE2ENamed(t, s.addr, "admin", e2eAdminLogin, e2eAdminPass)
	user := connectE2ENamed(t, s.addr, "mine", "named", "")
	names := func() []string { return userNames(t, admin) }
	require.Equal(t, []string{"admin", "mine"}, names())

	save := func(access hotline.AccessBitmap) {
		t.Helper()
		require.False(t, isError(admin.roundTrip(newReq(hotline.TranSetUser,
			hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("named"))),
			hotline.NewField(hotline.FieldUserName, []byte("Account Name")),
			hotline.NewField(hotline.FieldUserAccess, access[:]),
		))))
	}
	save(hotline.AccessBitmap{})
	assert.Equal(t, []string{"admin", "Account Name"}, names())

	// A name asked for meanwhile is not taken, and is the one that comes back.
	require.NoError(t, user.client.Send(t.Context(), newReq(hotline.TranSetClientUserInfo, hotline.NewField(hotline.FieldUserName, []byte("later")))))
	user.roundTrip(newReq(hotline.TranKeepAlive))
	assert.Equal(t, []string{"admin", "Account Name"}, names())

	save(access)
	assert.Equal(t, []string{"admin", "later"}, names())
}

// The sessions of a deleted account are told and hung up on at once.
func TestE2E_DeletedAccountIsHungUpOnAtOnce(t *testing.T) {
	s := startE2EServer(t)
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("doomed", "Doomed", "", hotline.AccessBitmap{})))
	admin := connectE2ENamed(t, s.addr, "admin", e2eAdminLogin, e2eAdminPass)
	user := connectE2ENamed(t, s.addr, "doomed", "doomed", "")
	userID := findUserID(t, admin.roundTrip(newReq(hotline.TranGetUserNameList)), "Doomed")

	start := time.Now()
	require.False(t, isError(admin.roundTrip(newReq(hotline.TranDeleteUser,
		hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("doomed"))),
	))))
	notice := user.waitFor(hotline.TranServerMsg)
	assert.Equal(t, ErrMsgAccountDeleted, string(notice.Field(hotline.FieldData).Data))
	require.Eventually(t, func() bool { return s.srv.ClientMgr.Get(userID) == nil }, time.Second, 5*time.Millisecond)
	assert.Less(t, time.Since(start), time.Second)
}

// One record of a 349 that fails does not keep the ones after it from being carried out.
func TestUpdateUserCarriesOnAfterAFailedRecord(t *testing.T) {
	cc := fieldValidationClient(t)
	record := func(fields ...hotline.Field) hotline.Field {
		return accountSubfields(t, fields...)
	}
	login := func(s string) hotline.Field {
		return hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte(s)))
	}
	old := func(s string) hotline.Field {
		return hotline.NewField(hotline.FieldData, hotline.Obfuscate([]byte(s)))
	}
	access := hotline.NewField(hotline.FieldUserAccess, make([]byte, 8))

	req := NewTransaction(hotline.TranUpdateUser, cc.ID,
		record(old("missing")), // delete an account that is not there
		record(login("made"), hotline.NewField(hotline.FieldUserName, []byte("Made")), access),
	)
	replies := HandleUpdateUser(cc, &req)
	require.Len(t, replies, 1)
	assert.Equal(t, ErrMsgSaveAccounts, string(replies[0].Field(hotline.FieldError).Data))
	assert.NotNil(t, cc.Server.AccountManager.Get("made"))

	// An old login that no account has makes nothing.
	req = NewTransaction(hotline.TranUpdateUser, cc.ID, record(old("nobody"), login("nobody"), access))
	replies = HandleUpdateUser(cc, &req)
	require.Len(t, replies, 1)
	assert.Equal(t, ErrMsgSaveAccounts, string(replies[0].Field(hotline.FieldError).Data))
	assert.Nil(t, cc.Server.AccountManager.Get("nobody"))

	// No record at all is an error.
	req = NewTransaction(hotline.TranUpdateUser, cc.ID)
	replies = HandleUpdateUser(cc, &req)
	require.Len(t, replies, 1)
	assert.Equal(t, ErrMsgSaveAccounts, string(replies[0].Field(hotline.FieldError).Data))

	// An empty login counts as one that is taken: a server message, and no error.
	req = NewTransaction(hotline.TranUpdateUser, cc.ID, record(hotline.NewField(hotline.FieldUserLogin, nil), access))
	replies = HandleUpdateUser(cc, &req)
	require.Len(t, replies, 2)
	assert.Equal(t, "Cannot create account \xd2\xd3 because there is already an account with that login.", string(replies[0].Field(hotline.FieldData).Data))
	assert.True(t, replies[1].IsReply)
	assert.Zero(t, replies[1].ErrorCode)
}

// As on the original server, a user who disconnects himself gets no reply.
func TestE2E_KickingOneselfGetsNoReply(t *testing.T) {
	s := startE2EServer(t)
	var access hotline.AccessBitmap
	access.Set(hotline.AccessDisconUser)
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("bouncer", "Bouncer", "", access)))
	admin := connectE2ENamed(t, s.addr, "bouncer", "bouncer", "")
	id := findUserID(t, admin.roundTrip(newReq(hotline.TranGetUserNameList)), "Bouncer")
	replies := make(chan struct{}, 1)
	admin.client.HandleFunc(hotline.TranDisconnectUser, func(context.Context, *hotline.Client, *hotline.Transaction) ([]hotline.Transaction, error) {
		replies <- struct{}{}
		return nil, nil
	})
	require.NoError(t, admin.client.Send(t.Context(), newReq(hotline.TranDisconnectUser, hotline.NewField(hotline.FieldUserID, id.Bytes()))))
	defer func() { assert.Empty(t, replies) }()
	require.Eventually(t, func() bool { return s.srv.ClientMgr.Get(id) == nil }, 5*time.Second, 5*time.Millisecond)
}

// fileReq returns a file request of cc's for the item name in the folder at dir ("" for the root).
func fileReq(cc *ClientConn, kind hotline.TranType, dir, name string, fields ...hotline.Field) *Transaction {
	all := []hotline.Field{hotline.NewField(hotline.FieldFileName, []byte(name))}
	if dir != "" {
		all = append(all, hotline.NewField(hotline.FieldFilePath, encodeFilePath(dir)))
	}
	req := NewTransaction(kind, cc.ID, append(all, fields...)...)
	return &req
}

// one returns the only transaction in replies, which must not be an error.
func one(t *testing.T, replies []Transaction) Transaction {
	t.Helper()
	require.Len(t, replies, 1)
	require.Zero(t, replies[0].ErrorCode, "%s", replies[0].Field(hotline.FieldError).Data)
	return replies[0]
}

// An alias is described as the item it leads to, and shares its comment.
func TestAliasIsDescribedAsItsOriginal(t *testing.T) {
	cc := fieldValidationClient(t)
	root := cc.FileRoot()
	require.NoError(t, os.WriteFile(filepath.Join(root, "orig.zip"), []byte("0123456789"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf(RsrcForkNameTemplate, "orig.zip")), []byte("RSRC"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "Folder", "in"), 0o755))
	require.NoError(t, os.Mkdir(filepath.Join(root, "New"), 0o755))
	into := hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("New"))
	one(t, HandleMakeAlias(cc, fileReq(cc, hotline.TranMakeFileAlias, "", "orig.zip", into)))
	one(t, HandleMakeAlias(cc, fileReq(cc, hotline.TranMakeFileAlias, "", "Folder", into)))

	original := one(t, HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "", "orig.zip")))
	alias := one(t, HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "New", "orig.zip")))
	assert.Equal(t, string(original.Field(hotline.FieldFileTypeString).Data)+" (alias)", string(alias.Field(hotline.FieldFileTypeString).Data))
	assert.Equal(t, original.Field(hotline.FieldFileType).Data, alias.Field(hotline.FieldFileType).Data)
	assert.Equal(t, original.Field(hotline.FieldFileCreatorString).Data, alias.Field(hotline.FieldFileCreatorString).Data)
	assert.Equal(t, beNum(14), alias.Field(hotline.FieldFileSize).Data, "both forks of the original")

	folder := one(t, HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "New", "Folder")))
	assert.Equal(t, "Folder Alias", string(folder.Field(hotline.FieldFileTypeString).Data))
	assert.Equal(t, "fldr", string(folder.Field(hotline.FieldFileType).Data))

	// In a list the alias of a file has its original's type, creator and size.
	list := one(t, HandleGetFileNameList(cc, fileReq(cc, hotline.TranGetFileNameList, "New", "")))
	listed := map[string]hotline.FileNameWithInfo{}
	for _, f := range list.Fields {
		var item hotline.FileNameWithInfo
		require.NoError(t, item.UnmarshalBinary(f.Data))
		listed[string(item.Name)] = item
	}
	require.Contains(t, listed, "orig.zip")
	assert.Equal(t, original.Field(hotline.FieldFileType).Data, []byte(listed["orig.zip"].Type))
	assert.Equal(t, uint32(14), listed["orig.zip"].Size)

	// A comment set on the alias is the original's, and the alias shows the original's.
	comment := hotline.NewField(hotline.FieldFileComment, []byte("shared"))
	one(t, HandleSetFileInfo(cc, fileReq(cc, hotline.TranSetFileInfo, "New", "orig.zip", comment)))
	original = one(t, HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "", "orig.zip")))
	assert.Equal(t, "shared", string(original.Field(hotline.FieldFileComment).Data))
	alias = one(t, HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "New", "orig.zip")))
	assert.Equal(t, "shared", string(alias.Field(hotline.FieldFileComment).Data))
	assert.NoFileExists(t, filepath.Join(root, "New", fmt.Sprintf(InfoForkNameTemplate, "orig.zip")))
}

// A file whose upload has not finished can have an alias.
func TestAliasOfAPartialFile(t *testing.T) {
	cc := fieldValidationClient(t)
	root := cc.FileRoot()
	require.NoError(t, os.WriteFile(filepath.Join(root, "part.bin"+IncompleteFileSuffix), []byte("012"), 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(root, "New"), 0o755))
	into := hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("New"))
	one(t, HandleMakeAlias(cc, fileReq(cc, hotline.TranMakeFileAlias, "", "part.bin", into)))
	_, err := os.Lstat(filepath.Join(root, "New", "part.bin"))
	require.NoError(t, err)

	// Of a file that is not there at all there is still none.
	replies := HandleMakeAlias(cc, fileReq(cc, hotline.TranMakeFileAlias, "", "none.bin", into))
	require.Len(t, replies, 1)
	assert.NotZero(t, replies[0].ErrorCode)
}

func TestMoveIntoTheSameFolderAndRenameToNothing(t *testing.T) {
	cc := fieldValidationClient(t)
	root := cc.FileRoot()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "Sub", "Inner"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "Sub", "a.txt"), []byte("a"), 0o644))

	// Moving an item into the folder it is in changes nothing, and is no error.
	for _, name := range []string{"a.txt", "Inner"} {
		one(t, HandleMoveFile(cc, fileReq(cc, hotline.TranMoveFile, "Sub", name, hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("Sub")))))
	}
	assert.FileExists(t, filepath.Join(root, "Sub", "a.txt"))
	assert.DirExists(t, filepath.Join(root, "Sub", "Inner"))

	// An empty new name leaves the name as it is, and the comment that comes with it is set.
	one(t, HandleSetFileInfo(cc, fileReq(cc, hotline.TranSetFileInfo, "Sub", "a.txt",
		hotline.NewField(hotline.FieldFileNewName, []byte{}),
		hotline.NewField(hotline.FieldFileComment, []byte("kept")),
	)))
	assert.FileExists(t, filepath.Join(root, "Sub", "a.txt"))
	info := one(t, HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "Sub", "a.txt")))
	assert.Equal(t, "kept", string(info.Field(hotline.FieldFileComment).Data))
}

// The comment is dealt with before the right to rename.
func TestCommentIsSetBeforeTheRenameIsRefused(t *testing.T) {
	cc := fieldValidationClient(t)
	root := cc.FileRoot()
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o644))
	both := []hotline.Field{
		hotline.NewField(hotline.FieldFileNewName, []byte("b.txt")),
		hotline.NewField(hotline.FieldFileComment, []byte("noted")),
	}

	// Someone who may do neither is told about comments.
	cc.Account.Access = hotline.AccessBitmap{}
	replies := HandleSetFileInfo(cc, fileReq(cc, hotline.TranSetFileInfo, "", "a.txt", both...))
	require.Len(t, replies, 1)
	assert.Equal(t, ErrMsgNotAllowedSetCommentsFiles, string(replies[0].Field(hotline.FieldError).Data))

	// Someone who may comment has the comment set and is then refused the rename.
	cc.Account.Access.Set(hotline.AccessSetFileComment)
	replies = HandleSetFileInfo(cc, fileReq(cc, hotline.TranSetFileInfo, "", "a.txt", both...))
	require.Len(t, replies, 1)
	assert.Equal(t, ErrMsgNotAllowedRenameFiles, string(replies[0].Field(hotline.FieldError).Data))
	assert.FileExists(t, filepath.Join(root, "a.txt"))
	info := one(t, HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "", "a.txt")))
	assert.Equal(t, "noted", string(info.Field(hotline.FieldFileComment).Data))
}

// Anyone who can see a Drop Box in a list can have the info of the folder itself, and no more.
func TestInfoOfADropBoxItself(t *testing.T) {
	cc := fieldValidationClient(t)
	root := cc.FileRoot()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "Drop Box", "Inner Drop Box"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "Drop Box", "secret.txt"), []byte("s"), 0o644))
	cc.Account.Access = hotline.AccessBitmap{}

	info := one(t, HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "", "Drop Box")))
	assert.Equal(t, "fldr", string(info.Field(hotline.FieldFileType).Data))
	assert.Equal(t, "Folder", string(info.Field(hotline.FieldFileTypeString).Data))

	for _, inside := range []string{"secret.txt", "Inner Drop Box"} {
		replies := HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "Drop Box", inside))
		require.Len(t, replies, 1)
		assert.Equal(t, ErrMsgNotAllowedViewDropBoxes, string(replies[0].Field(hotline.FieldError).Data), inside)
	}
}

// There is no transfer when there is nothing to send: the reply has no reference number.
func TestDownloadOfNothingHasNoReference(t *testing.T) {
	cc := fieldValidationClient(t)
	root := cc.FileRoot()
	require.NoError(t, os.WriteFile(filepath.Join(root, "empty.txt"), nil, 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(root, "Empty"), 0o755))

	preview := one(t, HandleDownloadFile(cc, fileReq(cc, hotline.TranDownloadFile, "", "empty.txt", hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 2}))))
	require.Len(t, preview.Fields, 1)
	assert.Equal(t, beNum(0), preview.Field(hotline.FieldTransferSize).Data)

	folder := one(t, HandleDownloadFolder(cc, fileReq(cc, hotline.TranDownloadFldr, "", "Empty")))
	assert.Nil(t, folder.Field(hotline.FieldRefNum).Data)
	assert.Zero(t, fieldNumber(folder.Field(hotline.FieldFolderItemCount).Data))
	assert.Empty(t, cc.ClientFileTransferMgr.Get(FileDownload))
	assert.Empty(t, cc.ClientFileTransferMgr.Get(FolderDownload))

	// The file itself is a download like any other: its headers are sent.
	whole := one(t, HandleDownloadFile(cc, fileReq(cc, hotline.TranDownloadFile, "", "empty.txt")))
	assert.NotNil(t, whole.Field(hotline.FieldRefNum).Data)
}

// Only option 1 asks to resume an upload, and the answer names both forks.
func TestUploadResumeOptionAndForks(t *testing.T) {
	cc := fieldValidationClient(t)
	cc.Server.Config.PreserveResourceForks = true
	root := cc.FileRoot()
	require.NoError(t, os.WriteFile(filepath.Join(root, "part.bin"+IncompleteFileSuffix), []byte("0123"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf(RsrcForkNameTemplate, "part.bin")), []byte("AB"), 0o644))

	for _, option := range [][]byte{{0, 0}, {0, 2}} {
		replies := HandleUploadFile(cc, fileReq(cc, hotline.TranUploadFile, "", "part.bin", hotline.NewField(hotline.FieldFileTransferOptions, option)))
		require.Len(t, replies, 1)
		assert.Equal(t, macText(ErrMsgFileUploadConflictTemplate, "part.bin"), string(replies[0].Field(hotline.FieldError).Data))
	}

	reply := one(t, HandleUploadFile(cc, fileReq(cc, hotline.TranUploadFile, "", "part.bin", hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 1}))))
	var resume hotline.FileResumeData
	require.NoError(t, resume.UnmarshalBinary(reply.Field(hotline.FieldFileResumeData).Data))
	assert.Equal(t, []hotline.ForkOffset{
		{Fork: hotline.ForkTypeDATA, Offset: 4},
		{Fork: hotline.ForkTypeMACR, Offset: 2},
	}, resume.Forks)
}

// A resumed upload adds to the resource fork from the offset the client was given.
func TestResumedUploadAddsToTheResourceFork(t *testing.T) {
	root := t.TempDir()
	store := tempStore()
	full := filepath.Join(root, "f.bin")
	require.NoError(t, os.WriteFile(full+IncompleteFileSuffix, []byte("012"), 0o644))
	rsrcPath := filepath.Join(root, fmt.Sprintf(RsrcForkNameTemplate, "f.bin"))
	require.NoError(t, os.WriteFile(rsrcPath, []byte("AB"), 0o644))

	ft := &FileTransfer{
		bytesSentCounter: &WriteCounter{},
		FileResumeData:   uploadResumeData(store, full, 3, true),
	}
	require.Equal(t, uint32(2), ft.FileResumeData.Forks[1].Offset)
	payload := bytes.NewBuffer(flatFileBytes("f.bin", []byte("345"), []byte("CD")))
	require.NoError(t, UploadHandler(payload, full, ft, store, NewTestLogger(), true))

	data, err := os.ReadFile(full)
	require.NoError(t, err)
	assert.Equal(t, "012345", string(data))
	rsrc, err := os.ReadFile(rsrcPath)
	require.NoError(t, err)
	assert.Equal(t, "ABCD", string(rsrc))
}

// A folder upload that announces no items makes the folder and is done.
func TestFolderUploadWithoutItems(t *testing.T) {
	cc := fieldValidationClient(t)
	root := cc.FileRoot()
	size := hotline.NewField(hotline.FieldTransferSize, be32(164))

	for name, fields := range map[string][]hotline.Field{
		"NoCount":   {size},
		"ZeroCount": {size, hotline.NewField(hotline.FieldFolderItemCount, []byte{0, 0})},
		"Neither":   nil,
	} {
		reply := one(t, HandleUploadFolder(cc, fileReq(cc, hotline.TranUploadFldr, "", name, fields...)))
		assert.Empty(t, reply.Fields, name)
		assert.DirExists(t, filepath.Join(root, name))
	}
	assert.Empty(t, cc.ClientFileTransferMgr.Get(FolderUpload))

	// Without a transfer size the upload is accepted.
	reply := one(t, HandleUploadFolder(cc, fileReq(cc, hotline.TranUploadFldr, "", "NoSize", hotline.NewField(hotline.FieldFolderItemCount, []byte{0, 1}))))
	assert.NotNil(t, reply.Field(hotline.FieldRefNum).Data)
}

// A transfer connection that says it is for a folder gets nothing of a file download.
func TestE2E_FolderTransferForAFileDownload(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)
	reply := c.roundTrip(newReq(hotline.TranDownloadFile, hotline.NewField(hotline.FieldFileName, []byte("testfile.txt"))))
	header := htxfHeader(refNum(t, reply), 0)
	binary.BigEndian.PutUint16(header[12:14], uint16(hotline.TransferTypeFolder))

	conn, err := net.DialTimeout("tcp", s.xferAddr, 5*time.Second)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, err = conn.Write(header)
	require.NoError(t, err)
	got, err := io.ReadAll(conn)
	require.NoError(t, err, "the server closes the connection")
	assert.Empty(t, got)
}

// rawSession opens a session without the client library, so that a test can write what a client
// would not: it shakes hands and logs in as the administrator, and returns the connection with a
// function that reads the next transaction the server sends.
func rawSession(t *testing.T, addr string) (net.Conn, func() (hotline.Transaction, error)) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))

	_, err = conn.Write([]byte("TRTPHOTL\x00\x01\x00\x02"))
	require.NoError(t, err)
	answer := make([]byte, 8)
	_, err = io.ReadFull(conn, answer)
	require.NoError(t, err)
	require.Equal(t, []byte("TRTP\x00\x00\x00\x00"), answer)

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 4096), 1<<20)
	scanner.Split(hotline.TransactionScanner)
	next := func() (hotline.Transaction, error) {
		var tran hotline.Transaction
		if !scanner.Scan() {
			return tran, cmp.Or(scanner.Err(), io.EOF)
		}
		return tran, tran.UnmarshalBinary(bytes.Clone(scanner.Bytes()))
	}

	login := hotline.NewTransaction(hotline.TranLogin,
		hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte(e2eAdminLogin))),
		hotline.NewField(hotline.FieldUserPassword, hotline.Obfuscate([]byte(e2eAdminPass))),
		hotline.NewField(hotline.FieldUserName, []byte("raw")),
		hotline.NewField(hotline.FieldUserIconID, []byte{0, e2eIcon}),
	)
	login.ID = 1
	b, err := login.MarshalBinary()
	require.NoError(t, err)
	_, err = conn.Write(b)
	require.NoError(t, err)
	for {
		tran, err := next()
		require.NoError(t, err)
		if tran.IsReply && tran.ID == login.ID {
			require.Zero(t, tran.ErrorCode)
			return conn, next
		}
	}
}

// As Hotline Server 1.9.1 does, the server answers a handshake for TRTP that it does not go on
// with with error code 1 and hangs up, and says nothing to another protocol.
func TestE2E_HandshakeAnswers(t *testing.T) {
	s := startE2EServer(t)
	for handshake, want := range map[string]string{
		"TRTPHOTL\x00\x01\x00\x02": "TRTP\x00\x00\x00\x00",
		"TRTPHOTL\x00\x01\x00\x03": "TRTP\x00\x00\x00\x00",
		"TRTPABCD\x00\x01\x00\x02": "TRTP\x00\x00\x00\x01",
		"TRTPHOTL\x00\x02\x00\x02": "TRTP\x00\x00\x00\x01",
		"TRTPHOTL\x00\x00\x00\x02": "TRTP\x00\x00\x00\x01",
		"TRTPHOTL\x00\x01\x00\x01": "TRTP\x00\x00\x00\x01",
		"XXXXHOTL\x00\x01\x00\x02": "",
	} {
		conn, err := net.Dial("tcp", s.addr)
		require.NoError(t, err)
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		_, err = conn.Write([]byte(handshake))
		require.NoError(t, err)
		answer := make([]byte, len(want))
		_, err = io.ReadFull(conn, answer)
		require.NoError(t, err, "%q", handshake)
		assert.Equal(t, want, string(answer), "%q", handshake)
		if !strings.HasSuffix(want, "\x00") || want == "" {
			_, err = conn.Read(make([]byte, 1))
			assert.ErrorIs(t, err, io.EOF, "%q: hung up on", handshake)
		}
		_ = conn.Close()
	}
}

// A transaction marked as a reply is not a request: nothing is done and nothing is answered,
// whatever the value of the flag.
func TestE2E_ReplyFlagOnARequestIsIgnored(t *testing.T) {
	s := startE2EServer(t)
	conn, next := rawSession(t, s.addr)

	for _, flag := range []byte{1, 2} {
		marked := hotline.NewTransaction(hotline.TranGetUserNameList)
		marked.ID = 1000 + uint32(flag)
		b, err := marked.MarshalBinary()
		require.NoError(t, err)
		b[1] = flag
		plain := hotline.NewTransaction(hotline.TranGetUserNameList)
		plain.ID = 2000 + uint32(flag)
		p, err := plain.MarshalBinary()
		require.NoError(t, err)
		_, err = conn.Write(append(b, p...))
		require.NoError(t, err)
		for {
			tran, err := next()
			require.NoError(t, err)
			require.NotEqual(t, marked.ID, tran.ID, "flag %d", flag)
			if tran.IsReply && tran.ID == plain.ID {
				break
			}
		}
	}
}

// A header that announces more than the server takes is hung up on at once, without waiting for
// a body that may never come.
func TestE2E_OversizeHeaderIsHungUpOn(t *testing.T) {
	s := startE2EServer(t)
	conn, next := rawSession(t, s.addr)

	header := make([]byte, 20)
	binary.BigEndian.PutUint16(header[2:], uint16(hotline.TranChatSend))
	binary.BigEndian.PutUint32(header[4:], 99)
	binary.BigEndian.PutUint32(header[12:], 1<<20)
	binary.BigEndian.PutUint32(header[16:], 1<<20)
	_, err := conn.Write(header)
	require.NoError(t, err)
	require.NoError(t, conn.SetDeadline(time.Now().Add(3*time.Second)))
	for {
		if _, err := next(); err != nil {
			assert.ErrorIs(t, err, io.EOF)
			return
		}
	}
}

// When a field comes twice in a request the last one counts.
func TestLastOfTwoFieldsCounts(t *testing.T) {
	req := NewTransaction(hotline.TranChatSend, 1,
		hotline.NewField(hotline.FieldData, []byte("first")), hotline.NewField(hotline.FieldData, []byte("last")))
	assert.Equal(t, "last", string(req.Field(hotline.FieldData).Data))
	assert.Empty(t, req.Field(hotline.FieldChatID).Data)
}

// What the server sends unasked has its fields in the order of Hotline Server 1.9.1, however the
// handler listed them. A reply is left as it is.
func TestNoticeFieldsAreWrittenInTheOriginalOrder(t *testing.T) {
	order := func(tran Transaction) (ids []hotline.FieldType) {
		b, err := tran.MarshalBinary()
		require.NoError(t, err)
		var back hotline.Transaction
		require.NoError(t, back.UnmarshalBinary(b))
		for _, f := range back.Fields {
			ids = append(ids, f.Type)
		}
		return ids
	}
	f := func(id hotline.FieldType) hotline.Field { return hotline.NewField(id, []byte{0, 1}) }

	assert.Equal(t, []hotline.FieldType{103, 104, 112, 102}, order(NewTransaction(hotline.TranNotifyChangeUser, 1, f(102), f(103), f(104), f(112))))
	assert.Equal(t, []hotline.FieldType{103, 102, 113, 101}, order(NewTransaction(hotline.TranServerMsg, 1, f(101), f(102), f(103), f(113))))
	// With a field 1.9.1 has no one place for, the handler's order stands.
	assert.Equal(t, []hotline.FieldType{101, 109}, order(NewTransaction(hotline.TranServerMsg, 1, f(101), f(109))))
	assert.Equal(t, []hotline.FieldType{109, 101}, order(NewTransaction(hotline.TranServerMsg, 1, f(109), f(101))))
	assert.Equal(t, []hotline.FieldType{114, 101}, order(NewTransaction(hotline.TranChatMsg, 1, f(114), f(101))))
	assert.Equal(t, []hotline.FieldType{114, 103, 102}, order(NewTransaction(hotline.TranInviteToChat, 1, f(114), f(102), f(103))))
	assert.Equal(t, []hotline.FieldType{114, 103, 104, 112, 102}, order(NewTransaction(hotline.TranNotifyChatChangeUser, 1, f(114), f(102), f(103), f(104), f(112))))

	reply := NewTransaction(hotline.TranServerMsg, 1, f(101), f(103))
	reply.IsReply = true
	assert.Equal(t, []hotline.FieldType{101, 103}, order(reply))
}

// Sizes and article numbers go out in two bytes when they fit, as the original servers send them.
func TestNumbersAreWrittenInTwoBytesWhenTheyFit(t *testing.T) {
	assert.Equal(t, []byte{0, 0}, beNum(0))
	assert.Equal(t, []byte{0xFF, 0xFF}, beNum(0xFFFF))
	assert.Equal(t, []byte{0, 1, 0, 0}, beNum(0x10000))
}

// A preview is asked for by the number 2, in a field of any width, and gets the data fork's size.
func TestPreviewOptionInAnyWidth(t *testing.T) {
	cc := fieldValidationClient(t)
	require.NoError(t, os.WriteFile(filepath.Join(cc.FileRoot(), "seven.txt"), []byte("1234567"), 0o644))

	for _, option := range [][]byte{{2}, {0, 2}, {0, 0, 0, 2}} {
		reply := one(t, HandleDownloadFile(cc, fileReq(cc, hotline.TranDownloadFile, "", "seven.txt", hotline.NewField(hotline.FieldFileTransferOptions, option))))
		assert.Equal(t, uint32(7), fieldNumber(reply.Field(hotline.FieldTransferSize).Data), "% x", option)
	}
	for _, option := range [][]byte{{1}, {0, 0, 2}, {}} {
		reply := one(t, HandleDownloadFile(cc, fileReq(cc, hotline.TranDownloadFile, "", "seven.txt", hotline.NewField(hotline.FieldFileTransferOptions, option))))
		assert.Greater(t, fieldNumber(reply.Field(hotline.FieldTransferSize).Data), uint32(7), "% x is the whole file", option)
	}
}

// Every file goes out with platform flags of 0, whatever the information fork its uploader
// sent has in them.
func TestPlatformFlagsAreSentAsZero(t *testing.T) {
	cc := fieldValidationClient(t)
	root := cc.FileRoot()
	require.NoError(t, os.WriteFile(filepath.Join(root, "flagged.txt"), []byte("text"), 0o644))
	info := hotline.InfoFork{
		Platform:         hotline.PlatformAMAC,
		TypeSignature:    "TEXT",
		CreatorSignature: "ttxt",
		PlatformFlags:    0x0100,
		Name:             []byte("flagged.txt"),
	}
	stored, err := info.MarshalBinary()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf(InfoForkNameTemplate, "flagged.txt")), stored, 0o644))

	for _, name := range []string{"flagged.txt", "seven.txt"} {
		if name == "seven.txt" {
			require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("1234567"), 0o644))
		}
		f, err := NewFile(cc.Server.FS, filepath.Join(root, name), 0)
		require.NoError(t, err)
		assert.Zero(t, f.Ffo.Info.PlatformFlags, name)
	}
}

// newsOrder returns the IDs of the category's articles as the list gives them, with each one's
// parent.
func newsOrder(t *testing.T, tn *ThreadedNewsYAML, category string) (ids, parents []uint32) {
	t.Helper()
	list, err := tn.ListArticles([]string{category})
	require.NoError(t, err)
	for _, a := range list.Articles {
		ids, parents = append(ids, a.ID), append(parents, a.ParentID)
	}
	return ids, parents
}

// newsCategoryOf makes a category with one article for each parent, numbered from 1.
func newsCategoryOf(t *testing.T, tn *ThreadedNewsYAML, category string, parents ...uint32) {
	t.Helper()
	require.NoError(t, tn.CreateGrouping(nil, category, newsCategory))
	for _, parent := range parents {
		require.NoError(t, tn.PostArticle([]string{category}, parent, NewsArticle{Title: "t", Data: "text"}))
	}
}

// As on Hotline Server 1.9.1, a category's articles are listed thread by thread.
func TestNewsListGoesThreadByThread(t *testing.T) {
	tn := newTestThreadedNews(t)
	// 1 [2 [3], 5], 4 [6], 7
	newsCategoryOf(t, tn, "Top", 0, 1, 2, 0, 1, 4, 0)
	ids, parents := newsOrder(t, tn, "Top")
	assert.Equal(t, []uint32{1, 2, 3, 5, 4, 6, 7}, ids)
	assert.Equal(t, []uint32{0, 1, 2, 1, 0, 4, 0}, parents)

	require.NoError(t, tn.Reload())
	ids, _ = newsOrder(t, tn, "Top")
	assert.Equal(t, []uint32{1, 2, 3, 5, 4, 6, 7}, ids, "after a restart")
}

// When an article goes and its replies stay, the first reply takes its place and the others
// become replies to that one, after the replies it has: the thread stays one thread.
func TestNewsRepliesOfADeletedArticleStayOneThread(t *testing.T) {
	tn := newTestThreadedNews(t)

	// Parent 1 with replies 2 and 3, a reply 4 to 2, and another article 5.
	newsCategoryOf(t, tn, "Flat", 0, 1, 1, 2, 0)
	require.NoError(t, tn.DeleteArticle([]string{"Flat"}, 1, false))
	ids, parents := newsOrder(t, tn, "Flat")
	assert.Equal(t, []uint32{2, 4, 3, 5}, ids)
	assert.Equal(t, []uint32{0, 2, 2, 0}, parents)

	newsCategoryOf(t, tn, "Mid", 0, 1, 1, 2, 0)
	require.NoError(t, tn.DeleteArticle([]string{"Mid"}, 2, false))
	ids, parents = newsOrder(t, tn, "Mid")
	assert.Equal(t, []uint32{1, 4, 3, 5}, ids, "the reply's reply stands where the reply stood")
	assert.Equal(t, []uint32{0, 1, 1, 0}, parents)

	// The order is not the order of the numbers, so it has to survive a restart.
	require.NoError(t, tn.Reload())
	ids, _ = newsOrder(t, tn, "Flat")
	assert.Equal(t, []uint32{2, 4, 3, 5}, ids)
	ids, _ = newsOrder(t, tn, "Mid")
	assert.Equal(t, []uint32{1, 4, 3, 5}, ids)

	newsCategoryOf(t, tn, "Deep", 0, 1, 1, 2, 0)
	require.NoError(t, tn.DeleteArticle([]string{"Deep"}, 1, true))
	ids, _ = newsOrder(t, tn, "Deep")
	assert.Equal(t, []uint32{5}, ids, "with its replies")
}

// An article's number is never given to another, even after a restart.
func TestNewsArticleNumbersAreNotGivenTwice(t *testing.T) {
	tn := newTestThreadedNews(t)
	newsCategoryOf(t, tn, "Leaf", 0, 1, 1)
	require.NoError(t, tn.DeleteArticle([]string{"Leaf"}, 3, false))
	require.NoError(t, tn.DeleteArticle([]string{"Leaf"}, 2, false))
	require.NoError(t, tn.Reload())

	require.NoError(t, tn.PostArticle([]string{"Leaf"}, 1, NewsArticle{Title: "late", Data: "text"}))
	ids, _ := newsOrder(t, tn, "Leaf")
	assert.Equal(t, []uint32{1, 4}, ids)
}

// The case of a bundle's or category's name does not matter.
func TestNewsNamesWithoutRegardToCase(t *testing.T) {
	tn := newTestThreadedNews(t)

	require.ErrorIs(t, tn.CreateGrouping(nil, "GENERAL", newsCategory), errNewsItemExists)
	require.ErrorIs(t, tn.CreateGrouping(nil, "archive", newsBundle), errNewsItemExists)

	require.NoError(t, tn.PostArticle([]string{"general"}, 0, NewsArticle{Title: "other case", Data: "text"}))
	require.NotNil(t, tn.GetArticle([]string{"GENERAL"}, 2))
	assert.Len(t, tn.NewsItem([]string{"General"}).Articles, 2, "one category, under the name it was made with")
	assert.Len(t, tn.GetCategories([]string{"ARCHIVE"}), 1)

	require.NoError(t, tn.DeleteNewsItem([]string{"ARCHIVE", "old news"}))
	assert.Empty(t, tn.GetCategories([]string{"Archive"}))
}

// An article keeps the flavor and flags it was posted with, and is given only in that flavor.
func TestNewsArticleFlavorAndFlags(t *testing.T) {
	tn := newTestThreadedNews(t)
	cc := newsHandlerConn(tn, "poster", hotline.AccessNewsPostArt, hotline.AccessNewsReadArt)
	path := hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath("General"))
	only := func(replies []Transaction) *Transaction {
		require.Len(t, replies, 1)
		return &replies[0]
	}
	post := func(fields ...hotline.Field) *Transaction {
		tran := NewTransaction(hotline.TranPostNewsArt, 0, append([]hotline.Field{path}, fields...)...)
		return only(HandlePostNewsArt(cc, &tran))
	}
	read := func(id byte, fields ...hotline.Field) *Transaction {
		tran := NewTransaction(hotline.TranGetNewsArtData, 0,
			append([]hotline.Field{path, hotline.NewField(hotline.FieldNewsArtID, []byte{id})}, fields...)...)
		return only(HandleGetNewsArtData(cc, &tran))
	}
	flavor := func(s string) hotline.Field { return hotline.NewField(hotline.FieldNewsArtDataFlav, []byte(s)) }
	text := hotline.NewField(hotline.FieldNewsArtData, []byte("<b>body</b>"))

	// Article 2: another flavor, flags in two bytes, and no parent field.
	require.Zero(t, post(text, flavor("text/html"), hotline.NewField(hotline.FieldNewsArtFlags, []byte{0, 5})).ErrorCode)
	// Article 3: no flavor is text/plain. Article 4: a flavor of 40 bytes is kept to 31.
	require.Zero(t, post(text).ErrorCode)
	require.Zero(t, post(text, flavor(strings.Repeat("f", 40))).ErrorCode)

	// No text, no article.
	assert.Equal(t, ErrMsgPostArticleInvalid, string(post(flavor("text/plain")).Field(hotline.FieldError).Data))
	assert.Equal(t, ErrMsgPostArticleInvalid, string(post(hotline.NewField(hotline.FieldNewsArtData, nil)).Field(hotline.FieldError).Data))
	require.Len(t, tn.NewsItem([]string{"General"}).Articles, 4)

	assert.Equal(t, ErrMsgArticleNotFound, string(read(2, flavor("text/plain")).Field(hotline.FieldError).Data))
	assert.Equal(t, ErrMsgArticleNotFound, string(read(2, flavor("TEXT/HTML")).Field(hotline.FieldError).Data))
	assert.Equal(t, ErrMsgArticleNotFound, string(read(2, flavor("")).Field(hotline.FieldError).Data))
	got := read(2, flavor("text/html"))
	require.Zero(t, got.ErrorCode)
	assert.Equal(t, "text/html", string(got.Field(hotline.FieldNewsArtDataFlav).Data))
	assert.Equal(t, "<b>body</b>", string(got.Field(hotline.FieldNewsArtData).Data))
	assert.Equal(t, ErrMsgArticleNotFound, string(read(2).Field(hotline.FieldError).Data), "a request that names no flavor is refused")
	assert.Equal(t, ErrMsgArticleNotFound, string(read(3).Field(hotline.FieldError).Data))

	assert.Zero(t, read(3, flavor("text/plain")).ErrorCode)
	assert.Zero(t, read(4, flavor(strings.Repeat("f", 31))).ErrorCode)
	assert.NotZero(t, read(4, flavor(strings.Repeat("f", 40))).ErrorCode)

	// The list gives each article its flavor and flags.
	listReq := NewTransaction(hotline.TranGetNewsArtNameList, 0, path)
	data := only(HandleGetNewsArtNameList(cc, &listReq)).Field(hotline.FieldNewsArtListData).Data
	var list hotline.NewsArticleList
	require.NoError(t, list.UnmarshalBinary(data))
	require.Len(t, list.Articles, 4)
	assert.Equal(t, uint32(5), list.Articles[1].Flags)
	assert.Equal(t, uint16(len("<b>body</b>")), list.Articles[1].ArticleSize)
	assert.Equal(t, 1, bytes.Count(data, []byte("\x09text/html")))
	assert.Equal(t, 2, bytes.Count(data, []byte("\x0atext/plain")))
	assert.Equal(t, 1, bytes.Count(data, append([]byte{31}, strings.Repeat("f", 31)...)))

	// And after a restart.
	require.NoError(t, tn.Reload())
	assert.Zero(t, read(2, flavor("text/html")).ErrorCode)
	assert.Equal(t, uint32(5), tn.GetArticle([]string{"General"}, 2).Flags)
}

// Only a bundle has a list of items, and a client that gave no version is sent the older form.
func TestNewsItemListForms(t *testing.T) {
	tn := newTestThreadedNews(t)
	cc := newsHandlerConn(tn, "reader", hotline.AccessNewsReadArt)
	list := func(path ...string) *Transaction {
		tran := NewTransaction(hotline.TranGetNewsCatNameList, 0)
		if len(path) > 0 {
			tran.Fields = append(tran.Fields, hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath(path...)))
		}
		replies := HandleGetNewsCatNameList(cc, &tran)
		require.Len(t, replies, 1)
		return &replies[0]
	}

	assert.Equal(t, ErrMsgNewsFolderNotFound, string(list("General").Field(hotline.FieldError).Data), "a category is no bundle")
	assert.Equal(t, ErrMsgNewsFolderNotFound, string(list("nope").Field(hotline.FieldError).Data))

	// No version: a byte for the kind, 1 for a bundle and 10 for a category, and the name.
	var old []string
	for _, f := range list().Fields {
		require.Equal(t, hotline.FieldNewsCatListData, f.Type)
		old = append(old, string(f.Data))
	}
	assert.Equal(t, []string{"\x01Archive", "\x0aGeneral"}, old)
	assert.Equal(t, "\x0aOld News", string(list("archive").Field(hotline.FieldNewsCatListData).Data))

	cc.Version, cc.SentVersion = 190, true
	for _, f := range list().Fields {
		assert.Equal(t, hotline.FieldNewsCatListData15, f.Type)
	}
}
