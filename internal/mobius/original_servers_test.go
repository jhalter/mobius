package mobius

// Regression tests for behavior that was compared with Hotline Server 1.2.3 and 1.9.1. Except where
// a test says otherwise, both original servers give the reply that it expects.

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireError checks that reply is an error with the given message.
func requireError(t *testing.T, want string, reply hotline.Transaction) {
	t.Helper()
	require.True(t, isError(reply), "want an error reply")
	assert.Equal(t, want, string(reply.Field(hotline.FieldError).Data))
}

func requestUpload(c *e2eClient, name string, size int, fields ...hotline.Field) hotline.Transaction {
	return c.roundTrip(newReq(hotline.TranUploadFile, append([]hotline.Field{
		hotline.NewField(hotline.FieldFileName, []byte(name)),
		hotline.NewField(hotline.FieldTransferSize, u32(uint32(size))),
	}, fields...)...))
}

func refNum(t *testing.T, reply hotline.Transaction) [4]byte {
	t.Helper()
	require.False(t, isError(reply), "%s", reply.Field(hotline.FieldError).Data)
	return [4]byte(reply.Field(hotline.FieldRefNum).Data)
}

func TestE2E_UploadAfterInterruptedUpload(t *testing.T) {
	t.Parallel() // uploads wait for the server to keep the file
	s := startE2EServer(t)
	c := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)
	partial := filepath.Join(s.cfgDir, "Files", "part.txt"+IncompleteFileSuffix)
	content := bytes.Repeat([]byte("0123456789"), 300)
	payload := buildUploadFFO("part.txt", content)

	// The first upload stops partway through the data fork.
	uploadOverTransferPort(t, s.xferAddr, refNum(t, requestUpload(c, "part.txt", len(payload))), payload[:1000])
	kept, err := os.ReadFile(partial)
	require.NoError(t, err)
	require.NotEmpty(t, kept)
	require.Less(t, len(kept), len(content))

	requireError(t, `Cannot accept upload because there is already a file named "part.txt". Try choosing a different Name.`,
		requestUpload(c, "part.txt", len(payload)))
	after, err := os.ReadFile(partial)
	require.NoError(t, err)
	assert.Equal(t, kept, after, "a refused upload must leave the partial file alone")

	// Resuming still works.
	reply := requestUpload(c, "part.txt", len(payload), hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 2}))
	ref := refNum(t, reply)
	var resume hotline.FileResumeData
	require.NoError(t, resume.UnmarshalBinary(reply.Field(hotline.FieldFileResumeData).Data))
	require.Equal(t, uint32(len(kept)), resume.Forks[0].Offset)
	uploadOverTransferPort(t, s.xferAddr, ref, buildUploadFFO("part.txt", content[len(kept):]))
	assert.Equal(t, content, readUploadedFile(t, s, "part.txt"))
}

// An upload that stopped before any of the file arrived left nothing to resume or to corrupt.
func TestE2E_UploadAfterEmptyPartialFile(t *testing.T) {
	t.Parallel() // uploads wait for the server to keep the file
	s := startE2EServer(t)
	c := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)
	require.NoError(t, os.WriteFile(filepath.Join(s.cfgDir, "Files", "again.txt"+IncompleteFileSuffix), nil, 0644))

	payload := buildUploadFFO("again.txt", []byte("whole file"))
	uploadOverTransferPort(t, s.xferAddr, refNum(t, requestUpload(c, "again.txt", len(payload))), payload)
	assert.Equal(t, "whole file", string(readUploadedFile(t, s, "again.txt")))
}

// Two uploads of one file can both be accepted before either sends anything. The second must not
// add its data to the first's.
func TestE2E_SecondUploadOfTheSameFile(t *testing.T) {
	t.Parallel() // uploads wait for the server to keep the file
	s := startE2EServer(t)
	c := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)
	content := bytes.Repeat([]byte("0123456789"), 300)
	payload := buildUploadFFO("twice.txt", content)

	first := refNum(t, requestUpload(c, "twice.txt", len(payload)))
	second := refNum(t, requestUpload(c, "twice.txt", len(payload)))
	uploadOverTransferPort(t, s.xferAddr, first, payload[:1000])
	partial := filepath.Join(s.cfgDir, "Files", "twice.txt"+IncompleteFileSuffix)
	kept, err := os.ReadFile(partial)
	require.NoError(t, err)

	// The server closes the connection, so sending the payload may fail; only the file matters.
	conn := dialTransfer(t, s.xferAddr, second, len(payload))
	_, _ = conn.Write(payload)
	_, _ = conn.Read(make([]byte, 1))

	after, err := os.ReadFile(partial)
	require.NoError(t, err)
	assert.Equal(t, kept, after)
	assert.NoFileExists(t, filepath.Join(s.cfgDir, "Files", "twice.txt"))
}

func TestE2E_MissingFiles(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)
	name := func(name string) hotline.Field { return hotline.NewField(hotline.FieldFileName, []byte(name)) }

	requireError(t, ErrMsgFileNotFound, c.roundTrip(newReq(hotline.TranGetFileInfo, name("nope"))))
	requireError(t, ErrMsgFileNotFound, c.roundTrip(newReq(hotline.TranDownloadFile, name("nope"))))
	requireError(t, ErrMsgFileNotFound, c.roundTrip(newReq(hotline.TranDownloadFile, name("testdir"))))
	requireError(t, ErrMsgFileNotFound, c.roundTrip(newReq(hotline.TranMakeFileAlias, name("nope"),
		hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("testdir")))))
	_, err := os.Lstat(filepath.Join(s.cfgDir, "Files", "testdir", "nope"))
	assert.ErrorIs(t, err, os.ErrNotExist, "a refused alias must not be created")

	// Files, folders and partial uploads that do exist still answer.
	require.NoError(t, os.WriteFile(filepath.Join(s.cfgDir, "Files", "partial.txt"+IncompleteFileSuffix), []byte("abc"), 0644))
	for _, existing := range []string{"testfile.txt", "testdir", "partial.txt"} {
		assert.False(t, isError(c.roundTrip(newReq(hotline.TranGetFileInfo, name(existing)))), existing)
	}
	assert.False(t, isError(c.roundTrip(newReq(hotline.TranDownloadFile, name("testfile.txt")))))
	assert.False(t, isError(c.roundTrip(newReq(hotline.TranMakeFileAlias, name("testfile.txt"),
		hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("testdir"))))))
}

func TestFormatChat(t *testing.T) {
	const alice = "        Alice:  "
	for _, tc := range []struct{ name, message, want string }{
		{"one line", "hello", "\r" + alice + "hello"},
		{"empty", "", "\r" + alice},
		{"carriage return", "one\r          Bob:  two", "\r" + alice + "one\r" + alice + "          Bob:  two"},
		{"line feed", "one\ntwo", "\r" + alice + "one\r" + alice + "two"},
		{"both", "one\r\ntwo", "\r" + alice + "one\r" + alice + "two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, string(formatChat(alice, tc.message)))
		})
	}
	assert.Len(t, formatChat(alice, strings.Repeat("\r", 60000)), LimitChatMsg)
	assert.Len(t, formatChat(alice, strings.Repeat("x", 60000)), LimitChatMsg)
}

// Every line of a chat message must start with its sender, whichever way the sender tries to fake
// a line from someone else.
func TestHandleChatSend_CannotFakeLines(t *testing.T) {
	const fake = "\r          Bob:  hi"
	for _, tc := range []struct {
		name, user, message string
		options             []byte
		want                string
	}{
		{"message", "Mallory", "x" + fake, nil, "\r      Mallory:  x\r      Mallory:            Bob:  hi"},
		{"emote", "Mallory", "waves" + fake, []byte{0, 1}, "\r*** Mallory waves\r*** Mallory           Bob:  hi"},
		{"name", "M\rBob:  hi", "x", nil, "\r   M Bob:  hi:  x"},
		{"name in emote", "M" + fake, "x", []byte{0, 1}, "\r*** M           Bob:  hi x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var access hotline.AccessBitmap
			access.Set(hotline.AccessSendChat)
			access.Set(hotline.AccessReadChat)
			srv := &Server{ClientMgr: NewMemClientMgr()}
			cc := &ClientConn{UserName: []byte(tc.user), Account: &Account{Access: access}, Server: srv}
			srv.ClientMgr.Add(cc)

			req := NewTransaction(hotline.TranChatSend, cc.ID,
				hotline.NewField(hotline.FieldData, []byte(tc.message)),
				hotline.NewField(hotline.FieldChatOptions, tc.options))
			res := HandleChatSend(cc, &req)
			require.Len(t, res, 1)
			assert.Equal(t, tc.want, string(res[0].Field(hotline.FieldData).Data))
		})
	}
}

func TestE2E_RequestsThatGetErrors(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)

	requireError(t, "Couldn't send your message because the client is not connected to this server.",
		c.roundTrip(newReq(hotline.TranSendInstantMsg,
			hotline.NewField(hotline.FieldUserID, []byte{0x7f, 0xff}),
			hotline.NewField(hotline.FieldData, []byte("hi")))))
	requireError(t, "Unknown transaction type!", c.roundTrip(newReq(hotline.TranType(999))))
	requireError(t, "Cannot join private chat because it has been closed already.",
		c.roundTrip(newReq(hotline.TranJoinChat, hotline.NewField(hotline.FieldChatID, []byte{1, 2, 3, 4}))))
}

// A private chat closes when its last member is gone, whether they left or disconnected.
func TestE2E_ClosedChat(t *testing.T) {
	s := startE2EServer(t)
	bob := connectE2ENamed(t, s.addr, "bob", "guest", "")
	bobID := findUserID(t, bob.roundTrip(newReq(hotline.TranGetUserNameList)), "bob")

	for _, tc := range []struct {
		name string
		end  func(alice *e2eClient, chatID []byte)
	}{
		{"last member leaves", func(alice *e2eClient, chatID []byte) {
			require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranLeaveChat, hotline.NewField(hotline.FieldChatID, chatID))))
			alice.roundTrip(newReq(hotline.TranGetUserNameList)) // the server has handled the leave
		}},
		{"last member disconnects", func(alice *e2eClient, _ []byte) {
			id := findUserID(t, alice.roundTrip(newReq(hotline.TranGetUserNameList)), alice.name)
			require.NoError(t, alice.client.Close())
			// Skip the notice for the previous case's client, which leaves when that case ends.
			for {
				left := bob.waitFor(hotline.TranNotifyDeleteUser)
				if bytes.Equal(left.Field(hotline.FieldUserID).Data, id.Bytes()) {
					return
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alice := connectE2ENamed(t, s.addr, tc.name, "guest", "")
			invite := alice.roundTrip(newReq(hotline.TranInviteNewChat, hotline.NewField(hotline.FieldUserID, bobID.Bytes())))
			require.False(t, isError(invite))
			chatID := invite.Field(hotline.FieldChatID).Data

			tc.end(alice, chatID)
			requireError(t, ErrMsgChatClosed, bob.roundTrip(newReq(hotline.TranJoinChat, hotline.NewField(hotline.FieldChatID, chatID))))
		})
	}
}

// Hotline Server 1.2.3 has no threaded news; these are the replies of 1.9.1.
func TestE2E_MissingNews(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2E(t, s.addr, "guest", "")
	request := func(tranType hotline.TranType, path []string, fields ...hotline.Field) hotline.Transaction {
		return c.roundTrip(newReq(tranType, append(fields, hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath(path...)))...))
	}

	for _, path := range [][]string{{"Missing"}, {"TestBundle", "Missing"}, {"Missing", "Deeper"}} {
		requireError(t, ErrMsgNewsFolderNotFound, request(hotline.TranGetNewsCatNameList, path))
	}
	for _, path := range [][]string{{"Missing"}, {"TestBundle", "Missing"}, {"TestBundle"}} {
		requireError(t, ErrMsgNewsCategoryNotFound, request(hotline.TranGetNewsArtNameList, path))
	}
	id := hotline.NewField(hotline.FieldNewsArtID, u32(1))
	requireError(t, ErrMsgNewsArticleNotFound, request(hotline.TranGetNewsArtData, []string{"Missing"}, id))
	requireError(t, ErrMsgNewsArticleNotFound, request(hotline.TranGetNewsArtData, []string{"TestCat"},
		hotline.NewField(hotline.FieldNewsArtID, u32(9999))))

	assert.False(t, isError(c.roundTrip(newReq(hotline.TranGetNewsCatNameList))), "the top level always exists")
	assert.False(t, isError(request(hotline.TranGetNewsCatNameList, []string{"TestBundle"})))
	assert.False(t, isError(request(hotline.TranGetNewsArtNameList, []string{"TestCat"})))
	assert.False(t, isError(request(hotline.TranGetNewsArtData, []string{"TestCat"}, id)))
}

// Ending a session on the server's side closes its connection, and the closed connection then ends
// the session again. Others must hear of it once.
func TestClientConn_DisconnectTwice(t *testing.T) {
	srv := &Server{ClientMgr: NewMemClientMgr(), Logger: NewTestLogger()}
	peer := &ClientConn{Server: srv}
	srv.ClientMgr.Add(peer)
	cc := &ClientConn{Server: srv, Connection: &nopCloserRWC{Buffer: &bytes.Buffer{}}}
	srv.ClientMgr.Add(cc)

	cc.Disconnect()
	cc.Disconnect()

	require.Len(t, peer.sendCh, 1)
	assert.Equal(t, hotline.TranNotifyDeleteUser, (<-peer.sendCh).Type)
}

// Hotline Server 1.2.3 cannot download folders; 1.9.1 announces the data and resource forks alone.
func TestCalcTotalSize_SidecarFiles(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "Sub"), 0755))
	for name, size := range map[string]int{
		"one.txt": 8, ".info_one.txt": 80, ".rsrc_one.txt": 5, ".DS_Store": 6148,
		"Sub/two.txt": 13, "Sub/.info_two.txt": 82,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0644))
	}

	got, err := CalcTotalSize(&OSFileStore{}, dir)
	require.NoError(t, err)
	assert.Equal(t, uint32(8+5+13), binary.BigEndian.Uint32(got))
}

// Hotline Server 1.9.1 shows a user who changes only their icon as "***". Keeping the name is
// better.
func TestE2E_IconChangeKeepsName(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	findUserID(t, c.roundTrip(newReq(hotline.TranGetUserNameList)), "bob")

	require.NoError(t, c.client.Send(t.Context(), newReq(hotline.TranSetClientUserInfo,
		hotline.NewField(hotline.FieldUserIconID, []byte{1, 0xf4}))))
	change := c.waitFor(hotline.TranNotifyChangeUser)
	assert.Equal(t, []byte{1, 0xf4}, change.Field(hotline.FieldUserIconID).Data)
	assert.Equal(t, "bob", string(change.Field(hotline.FieldUserName).Data))

	require.NoError(t, c.client.Send(t.Context(), newReq(hotline.TranSetClientUserInfo,
		hotline.NewField(hotline.FieldUserName, []byte("robert")))))
	change = c.waitFor(hotline.TranNotifyChangeUser)
	assert.Equal(t, "robert", string(change.Field(hotline.FieldUserName).Data))
	assert.Equal(t, []byte{1, 0xf4}, change.Field(hotline.FieldUserIconID).Data)
}
