package mobius

// Regression tests for behavior that was compared with Hotline Server 1.2.3 and 1.9.1. Except where
// a test says otherwise, both original servers give the reply that it expects.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
)

// macText is an error message as a server with the default encoding sends it.
func macText(message string, names ...any) string {
	cc := &ClientConn{Server: &Server{TextEncoder: charmap.Macintosh.NewEncoder()}}
	return cc.errText(message, names...)
}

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

	requireError(t, macText(ErrMsgFileUploadConflictTemplate, "part.txt"),
		requestUpload(c, "part.txt", len(payload)))
	after, err := os.ReadFile(partial)
	require.NoError(t, err)
	assert.Equal(t, kept, after, "a refused upload must leave the partial file alone")

	// Resuming still works.
	reply := requestUpload(c, "part.txt", len(payload), hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 1}))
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

// Two uploads of one new file can both connect before either has sent anything, when the partial
// file's size tells neither of the other. The second is turned away while the first runs.
func TestE2E_UploadOfAFileThatIsBeingUploaded(t *testing.T) {
	t.Parallel() // uploads wait for the server to keep the file
	s := startE2EServer(t)
	c := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)
	payload := buildUploadFFO("both.txt", []byte("0123456789"))
	ref := refNum(t, requestUpload(c, "both.txt", len(payload)))

	// As a first upload that has connected and sent nothing yet.
	end, ok := s.srv.uploads.begin(filepath.Join(s.cfgDir, "Files", "both.txt"))
	require.True(t, ok)

	// The server closes the connection, so sending the payload may fail; only the file matters.
	conn := dialTransfer(t, s.xferAddr, ref, len(payload))
	_, _ = conn.Write(payload)
	_, _ = conn.Read(make([]byte, 1))
	assert.NoFileExists(t, filepath.Join(s.cfgDir, "Files", "both.txt"+IncompleteFileSuffix))
	assert.NoFileExists(t, filepath.Join(s.cfgDir, "Files", "both.txt"))

	// Once the first is done the file can be uploaded.
	end()
	ref = refNum(t, requestUpload(c, "both.txt", len(payload)))
	uploadOverTransferPort(t, s.xferAddr, ref, payload)
	assert.Equal(t, "0123456789", string(readUploadedFile(t, s, "both.txt")))
}

func TestE2E_MissingFiles(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)
	name := func(name string) hotline.Field { return hotline.NewField(hotline.FieldFileName, []byte(name)) }

	requireError(t, macText(ErrMsgFileInfoNotFoundTemplate, "nope"), c.roundTrip(newReq(hotline.TranGetFileInfo, name("nope"))))
	requireError(t, macText(ErrMsgDownloadNotFoundTemplate, "nope"), c.roundTrip(newReq(hotline.TranDownloadFile, name("nope"))))
	requireError(t, macText(ErrMsgDownloadNotFoundTemplate, "testdir"), c.roundTrip(newReq(hotline.TranDownloadFile, name("testdir"))))
	requireError(t, macText(ErrMsgAliasNotFoundTemplate, "nope"), c.roundTrip(newReq(hotline.TranMakeFileAlias, name("nope"),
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
		{"emote", "Mallory", "waves" + fake, []byte{0, 1}, "\r *** Mallory waves\r *** Mallory           Bob:  hi"},
		{"name", "M\rBob:  hi", "x", nil, "\r   M Bob:  hi:  x"},
		{"name in emote", "M" + fake, "x", []byte{0, 1}, "\r *** M           Bob:  hi x"},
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
		requireError(t, ErrMsgArticleListNotFound, request(hotline.TranGetNewsArtNameList, path))
	}
	id := hotline.NewField(hotline.FieldNewsArtID, u32(1))
	requireError(t, ErrMsgArticleCategoryNotFound, request(hotline.TranGetNewsArtData, []string{"Missing"}, id))
	requireError(t, ErrMsgArticleNotFound, request(hotline.TranGetNewsArtData, []string{"TestCat"},
		hotline.NewField(hotline.FieldNewsArtID, u32(9999))))

	assert.False(t, isError(c.roundTrip(newReq(hotline.TranGetNewsCatNameList))), "the top level always exists")
	assert.False(t, isError(request(hotline.TranGetNewsCatNameList, []string{"TestBundle"})))
	assert.False(t, isError(request(hotline.TranGetNewsArtNameList, []string{"TestCat"})))
	plain := hotline.NewField(hotline.FieldNewsArtDataFlav, []byte(hotline.NewsFlavor))
	assert.False(t, isError(request(hotline.TranGetNewsArtData, []string{"TestCat"}, id, plain)))
	requireError(t, ErrMsgArticleNotFound, request(hotline.TranGetNewsArtData, []string{"TestCat"}, id))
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

	got, err := CalcTotalSize(tempStore(), dir)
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

// connectWaiting logs in as a guest who reads the agreement and does not answer it.
func connectWaiting(t *testing.T, s *e2eServer) *e2eClient {
	t.Helper()
	c, err := hotline.Dial(t.Context(), s.addr, hotline.Config{Login: "guest", Logger: NewTestLogger()})
	require.NoError(t, err)
	ec := &e2eClient{t: t, client: c, incCh: make(chan hotline.Transaction, 64), waiting: true}
	for _, tranType := range pushedTypes {
		c.HandleFunc(tranType, ec.dispatch)
	}
	c.HandleFunc(hotline.TranShowAgreement, func(context.Context, *hotline.Client, *hotline.Transaction) ([]hotline.Transaction, error) {
		return nil, nil
	})
	go func() { _ = c.Serve(t.Context()) }()
	t.Cleanup(func() { _ = c.Close() })
	return ec
}

// received returns the types that the server has sent on its own so far, without the user's access.
func (ec *e2eClient) received() []string {
	if ec.waiting {
		time.Sleep(150 * time.Millisecond) // it may ask for nothing, so give what was sent time to arrive
	} else {
		ec.roundTrip(newReq(hotline.TranKeepAlive)) // everything sent before this has arrived
	}
	ec.mu.Lock()
	defer ec.mu.Unlock()
	var types []string
	for _, tr := range ec.incoming {
		if tr.Type != hotline.TranUserAccess {
			types = append(types, tr.Type.String())
		}
	}
	return types
}

func userNames(t *testing.T, c *e2eClient) []string {
	t.Helper()
	var names []string
	for _, f := range c.roundTrip(newReq(hotline.TranGetUserNameList)).Fields {
		var u hotline.User
		require.NoError(t, u.UnmarshalBinary(f.Data))
		names = append(names, u.Name)
	}
	return names
}

// These are the rules of 1.9.1.
func TestE2E_UserIsNotPresentBeforeAgreeing(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	aliceID := findUserID(t, alice.roundTrip(newReq(hotline.TranGetUserNameList)), "alice")

	waiting := connectWaiting(t, s)
	require.Empty(t, waiting.received())
	waitingID := aliceID + 1
	require.NotNil(t, s.srv.ClientMgr.Get(waitingID))

	assert.Equal(t, []string{"alice"}, userNames(t, alice))

	require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranChatSend, hotline.NewField(hotline.FieldData, []byte("hi")))))
	require.False(t, isError(alice.roundTrip(newReq(hotline.TranUserBroadcast, hotline.NewField(hotline.FieldData, []byte("hi"))))))
	require.False(t, isError(alice.roundTrip(newReq(hotline.TranOldPostNews, hotline.NewField(hotline.FieldData, []byte("hi"))))))
	require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranSetClientUserInfo, hotline.NewField(hotline.FieldUserIconID, []byte{0, 9}))))
	toWaiting := hotline.NewField(hotline.FieldUserID, waitingID.Bytes())
	requireError(t, ErrMsgMessageNotSent, alice.roundTrip(newReq(hotline.TranSendInstantMsg, toWaiting, hotline.NewField(hotline.FieldData, []byte("hi")))))
	require.False(t, isError(alice.roundTrip(newReq(hotline.TranInviteNewChat, toWaiting))), "the chat opens without the user")
	assert.Empty(t, waiting.received())
	alice.waitFor(hotline.TranNotifyChangeUser) // of her own icon

	// Agreeing makes the user present.
	require.False(t, isError(waiting.roundTrip(newReq(hotline.TranAgreed, hotline.NewField(hotline.FieldUserName, []byte("bob"))))))
	joined := alice.waitFor(hotline.TranNotifyChangeUser)
	assert.Equal(t, "bob", string(joined.Field(hotline.FieldUserName).Data))
	assert.Equal(t, []string{"alice", "bob"}, userNames(t, alice))
	require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranChatSend, hotline.NewField(hotline.FieldData, []byte("hi")))))
	waiting.waitFor(hotline.TranChatMsg)
}

func TestE2E_WaitingUserLeavesUnannounced(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	aliceID := findUserID(t, alice.roundTrip(newReq(hotline.TranGetUserNameList)), "alice")
	before := alice.received()

	waiting := connectWaiting(t, s)
	waiting.received()
	require.NoError(t, waiting.client.Close())
	require.Eventually(t, func() bool { return s.srv.ClientMgr.Get(aliceID+1) == nil }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, before, alice.received())
}

// Nobody can use the server unseen by leaving the agreement unanswered: as Hotline Server 1.9.1
// does, Mobius hangs up, without an answer, on a client that asks for anything before it sends 121
// Agreed. That holds for a login with no name and for one with a name and icon 0, and for the
// banner and the keepalive as for any other request.
func TestE2E_RequestBeforeAgreeingHangsUp(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	aliceID := findUserID(t, alice.roundTrip(newReq(hotline.TranGetUserNameList)), "alice")
	before := alice.received()

	logins := map[string]hotline.Config{
		"no name":             {Login: "guest"},
		"a name and icon 0":   {Login: "guest", Username: "unseen", IconID: 0},
		"a name and icon 128": {Login: "guest", Username: "seen", IconID: 128},
	}
	requests := []hotline.Transaction{
		newReq(hotline.TranGetUserNameList),
		newReq(hotline.TranGetFileNameList),
		newReq(hotline.TranDownloadFile, hotline.NewField(hotline.FieldFileName, []byte("testfile.txt"))),
		newReq(hotline.TranChatSend, hotline.NewField(hotline.FieldData, []byte("from nobody"))),
		newReq(hotline.TranSendInstantMsg, hotline.NewField(hotline.FieldUserID, aliceID.Bytes()), hotline.NewField(hotline.FieldData, []byte("from nobody"))),
		newReq(hotline.TranSetClientUserInfo, hotline.NewField(hotline.FieldUserName, []byte("somebody"))),
		newReq(hotline.TranDownloadBanner),
		newReq(hotline.TranKeepAlive),
	}
	for _, what := range []string{"no name", "a name and icon 0"} {
		for _, request := range requests {
			cfg := logins[what]
			cfg.Logger = NewTestLogger()
			c, err := hotline.Dial(t.Context(), s.addr, cfg)
			require.NoError(t, err)
			go func() { _ = c.Serve(t.Context()) }()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			_, err = c.Do(ctx, request)
			cancel()
			var refused *hotline.ReplyError
			require.Error(t, err, "%v after a login with %s", request.Type, what)
			require.False(t, errors.As(err, &refused), "%v after a login with %s was answered: %v", request.Type, what, err)
			require.NotErrorIs(t, err, context.DeadlineExceeded, "%v after a login with %s left the connection open", request.Type, what)
			_ = c.Close()
		}
	}
	require.Eventually(t, func() bool { return len(s.srv.ClientMgr.List()) == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, before, alice.received(), "nobody was told of a user")
	assert.Equal(t, []string{"alice"}, userNames(t, alice))

	// A login with a name and an icon is the 1.2.3 client's: it is let straight in.
	cfg := logins["a name and icon 128"]
	cfg.Logger = NewTestLogger()
	c, err := hotline.Dial(t.Context(), s.addr, cfg)
	require.NoError(t, err)
	go func() { _ = c.Serve(t.Context()) }()
	t.Cleanup(func() { _ = c.Close() })
	_, err = c.Do(t.Context(), newReq(hotline.TranGetFileNameList))
	require.NoError(t, err)
	joined := alice.waitFor(hotline.TranNotifyChangeUser)
	assert.Equal(t, "seen", string(joined.Field(hotline.FieldUserName).Data))
}

func TestE2E_ChatNoticesAreForMembers(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", "guest", "")
	bob := connectE2ENamed(t, s.addr, "bob", "guest", "")
	carol := connectE2ENamed(t, s.addr, "carol", "guest", "")
	users := bob.roundTrip(newReq(hotline.TranGetUserNameList))
	bobID := findUserID(t, users, "bob")
	invite := alice.roundTrip(newReq(hotline.TranInviteNewChat, hotline.NewField(hotline.FieldUserID, bobID.Bytes())))
	chat := hotline.NewField(hotline.FieldChatID, invite.Field(hotline.FieldChatID).Data)
	notices := func(c *e2eClient) (n int) {
		for _, name := range c.received() {
			if name == hotline.TranNotifyChatChangeUser.String() || name == hotline.TranNotifyChatDeleteUser.String() {
				n++
			}
		}
		return n
	}

	require.False(t, isError(bob.roundTrip(newReq(hotline.TranJoinChat, chat))))
	assert.Equal(t, 1, notices(alice))
	again := bob.roundTrip(newReq(hotline.TranJoinChat, chat))
	require.False(t, isError(again))
	findUserID(t, again, "bob") // it still answers with the members
	assert.Equal(t, 1, notices(alice), "joining twice")
	assert.Equal(t, 0, notices(bob), "joining twice")

	require.NoError(t, carol.client.Send(t.Context(), newReq(hotline.TranLeaveChat, chat)))
	carol.received()
	assert.Equal(t, 1, notices(alice), "an outsider leaves")

	require.NoError(t, bob.client.Send(t.Context(), newReq(hotline.TranLeaveChat, chat)))
	bob.received()
	assert.Equal(t, 2, notices(alice), "a member leaves")
}

func TestIncompleteUploadIsDescribedAsPartial(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) { require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0644)) }
	info := hotline.NewInfoFork("part.txt", hotline.FileTime{}, hotline.FileType{TypeCode: "TEXT", CreatorCode: "ttxt"})
	infoData, err := info.MarshalBinary()
	require.NoError(t, err)
	write(".info_part.txt", infoData)
	write("part.txt"+IncompleteFileSuffix, []byte("half"))
	file := filepath.Join(dir, "part.txt")

	partial, err := newDownloadFile(tempStore(), file, nil, encoding.Nop.NewEncoder())
	require.NoError(t, err)
	assert.EqualValues(t, "HTft", partial.Ffo.Info.TypeSignature)
	assert.EqualValues(t, "HTLC", partial.Ffo.Info.CreatorSignature)

	// The type that the uploader gave the file is kept for when the upload is complete.
	kept, err := NewFile(tempStore(), file, 0)
	require.NoError(t, err)
	assert.EqualValues(t, "TEXT", kept.Ffo.Info.TypeSignature)

	write("part.txt", []byte("whole"))
	whole, err := newDownloadFile(tempStore(), file, nil, encoding.Nop.NewEncoder())
	require.NoError(t, err)
	assert.EqualValues(t, "TEXT", whole.Ffo.Info.TypeSignature)
}

func TestCreatorName(t *testing.T) {
	for code, want := range map[hotline.FourCC]string{"ttxt": "SimpleText", "TTXT": "SimpleText", "HTLC": "Hotline", "ogle": "ogle"} {
		assert.Equal(t, want, creatorName(&hotline.InfoFork{CreatorSignature: code}))
	}
}

// Clients keep a user who hangs up on a private chat's list until they are told that the user left
// the chat, whatever they are told about the server.
func TestE2E_HangingUpLeavesPrivateChats(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", "guest", "")
	bob := connectE2ENamed(t, s.addr, "bob", "guest", "")
	carol := connectE2ENamed(t, s.addr, "carol", "guest", "")
	bobID := findUserID(t, alice.roundTrip(newReq(hotline.TranGetUserNameList)), "bob")
	invite := alice.roundTrip(newReq(hotline.TranInviteNewChat, hotline.NewField(hotline.FieldUserID, bobID.Bytes())))
	chat := hotline.NewField(hotline.FieldChatID, invite.Field(hotline.FieldChatID).Data)
	require.False(t, isError(bob.roundTrip(newReq(hotline.TranJoinChat, chat))))

	require.NoError(t, bob.client.Close())

	left := alice.waitFor(hotline.TranNotifyChatDeleteUser)
	assert.Equal(t, chat.Data, left.Field(hotline.FieldChatID).Data)
	assert.Equal(t, bobID.Bytes(), left.Field(hotline.FieldUserID).Data)
	alice.waitFor(hotline.TranNotifyDeleteUser)
	carol.waitFor(hotline.TranNotifyDeleteUser)
	assert.NotContains(t, carol.received(), hotline.TranNotifyChatDeleteUser.String(), "carol was not in the chat")
}

func TestMemChatManager_LeaveAll(t *testing.T) {
	cm := NewMemChatManager()
	alice, bob := &ClientConn{ID: 1}, &ClientConn{ID: 2}
	shared, alone, others := cm.New(alice), cm.New(alice), cm.New(bob)
	require.True(t, cm.Join(shared, bob))

	assert.Equal(t, map[hotline.ChatID][]*ClientConn{shared: {bob}}, cm.LeaveAll(alice.ID))
	assert.Empty(t, cm.Members(alone))
	assert.Equal(t, []*ClientConn{bob}, cm.Members(others))
	assert.Empty(t, cm.LeaveAll(alice.ID))
}

func setInfo(cc *ClientConn, name string, fields ...hotline.Field) *Transaction {
	req := NewTransaction(hotline.TranSetFileInfo, cc.ID, append([]hotline.Field{hotline.NewField(hotline.FieldFileName, []byte(name))}, fields...)...)
	return &HandleSetFileInfo(cc, &req)[0]
}

func getInfo(cc *ClientConn, name string) *Transaction {
	req := NewTransaction(hotline.TranGetFileInfo, cc.ID, hotline.NewField(hotline.FieldFileName, []byte(name)))
	return &HandleGetFileInfo(cc, &req)[0]
}

func TestRenamedFolderKeepsItsComment(t *testing.T) {
	for _, store := range []FileStore{tempStore(), NewMemFileStore()} {
		root := t.TempDir()
		require.NoError(t, store.Mkdir(filepath.Join(root, "old"), 0755))
		cc := newRenameTestClient(t, root, "macintosh")
		cc.Server.FS = store
		require.Zero(t, setInfo(cc, "old", hotline.NewField(hotline.FieldFileComment, []byte("hi"))).ErrorCode)

		require.Zero(t, setInfo(cc, "old", hotline.NewField(hotline.FieldFileNewName, []byte("new"))).ErrorCode)

		reply := getInfo(cc, "new")
		assert.Equal(t, "hi", string(reply.Field(hotline.FieldFileComment).Data))
		require.NoError(t, store.Mkdir(filepath.Join(root, "old"), 0755))
		reply = getInfo(cc, "old")
		require.Zero(t, reply.ErrorCode)
		assert.Empty(t, reply.Field(hotline.FieldFileComment).Data, "another folder with the old name")
	}
}

// A folder is not renamed or moved while something is uploaded into it, at any depth: the upload
// would end at a path that is gone. Its comment can change, and so can a folder beside it.
func TestFolderWithARunningUploadStaysWhereItIs(t *testing.T) {
	for _, store := range []FileStore{tempStore(), NewMemFileStore()} {
		root := t.TempDir()
		for _, dir := range []string{"dest", "beside", "busy", filepath.Join("busy", "deep")} {
			require.NoError(t, store.Mkdir(filepath.Join(root, dir), 0755))
		}
		cc := newRenameTestClient(t, root, "macintosh")
		cc.Server.FS = store
		cc.Account.Access.Set(hotline.AccessMoveFolder)
		rename := hotline.NewField(hotline.FieldFileNewName, []byte("renamed"))
		move := func(name string) *Transaction {
			req := NewTransaction(hotline.TranMoveFile, cc.ID,
				hotline.NewField(hotline.FieldFileName, []byte(name)),
				hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("dest")))
			return &HandleMoveFile(cc, &req)[0]
		}

		end, ok := cc.Server.uploads.begin(filepath.Join(root, "busy", "deep", "new.jpg"))
		require.True(t, ok)
		still := macText(ErrMsgStillUploadingTemplate, "busy")
		assert.Equal(t, still, string(setInfo(cc, "busy", rename).Field(hotline.FieldError).Data))
		assert.Equal(t, still, string(move("busy").Field(hotline.FieldError).Data))
		assert.Zero(t, setInfo(cc, "busy", hotline.NewField(hotline.FieldFileComment, []byte("hi"))).ErrorCode)
		assert.Zero(t, move("beside").ErrorCode)
		end()

		// Nor while the folder that it is in is being uploaded: that upload saves into it.
		end, ok = cc.Server.uploads.begin(filepath.Join(root, "busy"))
		require.True(t, ok)
		still = macText(ErrMsgStillUploadingTemplate, "deep")
		inBusy := hotline.NewField(hotline.FieldFilePath, encodeFilePath("busy"))
		assert.Equal(t, still, string(setInfo(cc, "deep", inBusy, rename).Field(hotline.FieldError).Data))
		moveDeep := NewTransaction(hotline.TranMoveFile, cc.ID,
			hotline.NewField(hotline.FieldFileName, []byte("deep")), inBusy,
			hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("dest")))
		assert.Equal(t, still, string(HandleMoveFile(cc, &moveDeep)[0].Field(hotline.FieldError).Data))
		end()

		assert.Zero(t, move("busy").ErrorCode)
		_, err := store.Stat(filepath.Join(root, "dest", "busy"))
		assert.NoError(t, err)
	}
}

func TestUnfinishedUploadCanBeRenamedAndMoved(t *testing.T) {
	for _, store := range []FileStore{tempStore(), NewMemFileStore()} {
		root := t.TempDir()
		require.NoError(t, store.Mkdir(filepath.Join(root, "dest"), 0755))
		require.NoError(t, store.WriteFile(filepath.Join(root, "part.jpg"+IncompleteFileSuffix), []byte("half"), 0644))
		cc := newRenameTestClient(t, root, "macintosh")
		cc.Server.FS = store
		cc.Account.Access.Set(hotline.AccessMoveFile)
		rename := hotline.NewField(hotline.FieldFileNewName, []byte("new.jpg"))
		move := NewTransaction(hotline.TranMoveFile, cc.ID,
			hotline.NewField(hotline.FieldFileName, []byte("new.jpg")),
			hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("dest")))

		// Not while it is arriving, whether alone or in a folder.
		for _, uploading := range []string{filepath.Join(root, "part.jpg"), root} {
			end, _ := cc.Server.uploads.begin(uploading)
			assert.Equal(t, macText(ErrMsgStillUploadingTemplate, "part.jpg"),
				string(setInfo(cc, "part.jpg", rename).Field(hotline.FieldError).Data))
			end()
		}

		require.Zero(t, setInfo(cc, "part.jpg", rename, hotline.NewField(hotline.FieldFileComment, []byte("hi"))).ErrorCode)
		end, _ := cc.Server.uploads.begin(filepath.Join(root, "new.jpg"))
		require.NotZero(t, HandleMoveFile(cc, &move)[0].ErrorCode)
		end()
		require.Zero(t, HandleMoveFile(cc, &move)[0].ErrorCode)

		data, err := store.ReadFile(filepath.Join(root, "dest", "new.jpg"+IncompleteFileSuffix))
		require.NoError(t, err)
		assert.Equal(t, "half", string(data))
		// The comment did not save the type of a partial file, which would outlive the upload.
		file, err := NewFile(store, filepath.Join(root, "dest", "new.jpg"), 0)
		require.NoError(t, err)
		assert.Equal(t, "hi", string(file.Ffo.Info.Comment))
		assert.EqualValues(t, "JPEG", file.Ffo.Info.TypeSignature)
		entries, err := store.ReadDir(root)
		require.NoError(t, err)
		assert.Len(t, entries, 1, "nothing is left behind")
	}
}

func TestE2E_UploadInProgressCannotBeRenamed(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)
	payload := buildUploadFFO("slow.txt", []byte("0123456789"))
	conn := dialTransfer(t, s.xferAddr, refNum(t, requestUpload(c, "slow.txt", len(payload))), len(payload))
	_, err := conn.Write(payload[:len(payload)-5])
	require.NoError(t, err)
	rename := newReq(hotline.TranSetFileInfo,
		hotline.NewField(hotline.FieldFileName, []byte("slow.txt")),
		hotline.NewField(hotline.FieldFileNewName, []byte("other.txt")))
	require.Eventually(t, func() bool {
		reply := c.roundTrip(rename)
		return string(reply.Field(hotline.FieldError).Data) ==
			macText(ErrMsgStillUploadingTemplate, "slow.txt")
	}, 5*time.Second, 20*time.Millisecond)

	_, err = conn.Write(payload[len(payload)-5:])
	require.NoError(t, err)
	assert.Equal(t, "0123456789", string(readUploadedFile(t, s, "slow.txt")))
	require.False(t, isError(c.roundTrip(rename)))
}

// finishingUploadStore finishes an upload just after the folder that it is in has been read.
type finishingUploadStore struct {
	FileStore
	finish func()
}

func (s *finishingUploadStore) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := s.FileStore.ReadDir(name)
	s.finish()
	return entries, err
}

func TestListingWhileAnUploadFinishes(t *testing.T) {
	root := t.TempDir()
	name := filepath.Join(root, "new.txt")
	require.NoError(t, os.WriteFile(name+IncompleteFileSuffix, []byte("data"), 0644))
	store := &finishingUploadStore{FileStore: tempStore(), finish: sync.OnceFunc(func() {
		require.NoError(t, os.Rename(name+IncompleteFileSuffix, name))
	})}

	fields, err := GetFileNameList(store, root, nil, charmap.Macintosh.NewEncoder(), NewTestLogger())
	require.NoError(t, err)
	require.Len(t, fields, 1)
	var file hotline.FileNameWithInfo
	require.NoError(t, file.UnmarshalBinary(fields[0].Data))
	// The file is listed as it was when the folder was read: an upload of four bytes so far.
	assert.Equal(t, "new.txt", string(file.Name))
	assert.EqualValues(t, "HTft", file.Type)
	assert.EqualValues(t, 4, file.Size)

	_, err = GetFileNameList(store, filepath.Join(root, "missing"), nil, charmap.Macintosh.NewEncoder(), NewTestLogger())
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestNickname(t *testing.T) {
	for _, tt := range []struct{ name, sent, want string }{
		{"short", "bob", "bob"},
		{"blank", "", "***"},
		{"longest", strings.Repeat("n", 31), strings.Repeat("n", 31)},
		{"too long", strings.Repeat("n", 32), strings.Repeat("n", 31)},
		{"too long in Mac Roman", strings.Repeat("\x8e", 40), strings.Repeat("\x8e", 31)},
		{"too long in UTF-8", strings.Repeat("é", 20), strings.Repeat("é", 15)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, string(nickname([]byte(tt.sent))))
		})
	}
}

func TestE2E_NicknamesAreCutAndNeverBlank(t *testing.T) {
	s := startE2EServer(t)
	long, cut := strings.Repeat("abcde", 8), strings.Repeat("abcde", 8)[:31]
	name := func(n string) hotline.Field { return hotline.NewField(hotline.FieldUserName, []byte(n)) }

	c := connectE2ENamed(t, s.addr, long, e2eAdminLogin, e2eAdminPass)
	newName := func() string {
		change := c.waitFor(hotline.TranNotifyChangeUser)
		return string(change.Field(hotline.FieldUserName).Data)
	}
	assert.Equal(t, []string{cut}, userNames(t, c), "named at login")

	for sent, want := range map[string]string{"": "***", long: cut} {
		require.NoError(t, c.client.Send(t.Context(), newReq(hotline.TranSetClientUserInfo, name(sent))))
		assert.Equal(t, want, newName(), "renamed to %q", sent)
	}

	for sent, want := range map[string]string{"": "***", long + "2": cut} {
		waiting := connectWaiting(t, s)
		require.False(t, isError(waiting.roundTrip(newReq(hotline.TranAgreed, name(sent)))))
		assert.Equal(t, want, newName(), "agreed as %q", sent)
	}
}

// A name that is cut short for others is still the banned one.
func TestNicknameBanned(t *testing.T) {
	long := strings.Repeat("n", 40)
	srv, err := NewServer(WithLogger(NewTestLogger()))
	require.NoError(t, err)
	srv.BanList = &stubBanMgr{bannedNicknames: map[string]bool{long: true, "bad": true}}
	cc := srv.NewClientConn(nopReadWriteCloser{}, "127.0.0.1:1")
	account := &Account{Login: "a", Name: "Account"}
	account.Access.Set(hotline.AccessAnyName)
	cc.SetAccount(account)

	for sent, want := range map[string]bool{long: true, "bad": true, "good": false, strings.Repeat("n", 31): false} {
		cc.SetUserName(nickname([]byte(sent)))
		assert.Equal(t, want, cc.nicknameBanned([]byte(sent)), "%q", sent)
	}

	// Nobody sees the name that someone sends without the right to choose one.
	cc.SetAccount(&Account{Login: "a", Name: "Account"})
	cc.SetUserName([]byte("Account"))
	assert.False(t, cc.nicknameBanned([]byte("bad")))
}

// Someone who takes a banned nickname once logged in is told of the ban, like someone an admin bans,
// before the connection closes, and the reply to their next login says the same.
func TestE2E_BannedNicknameIsToldWhy(t *testing.T) {
	s := startE2EServer(t)
	require.NoError(t, s.srv.BanList.BanNickname("bad"))
	watcher := connectE2ENamed(t, s.addr, "watcher", e2eAdminLogin, e2eAdminPass)
	renamer := connectE2ENamed(t, s.addr, "good", e2eAdminLogin, e2eAdminPass)
	waiting := connectWaiting(t, s)
	watcher.waitFor(hotline.TranNotifyChangeUser)

	bad := hotline.NewField(hotline.FieldUserName, []byte("bad"))
	for name, tt := range map[string]struct {
		client *e2eClient
		take   hotline.TranType
	}{
		"agreeing": {waiting, hotline.TranAgreed},
		"renaming": {renamer, hotline.TranSetClientUserInfo},
	} {
		require.NoError(t, tt.client.client.Send(t.Context(), newReq(tt.take, bad)), name)
		message := tt.client.waitFor(hotline.TranServerMsg)
		assert.Equal(t, []hotline.Field{hotline.NewField(hotline.FieldData, []byte("You are permanently banned on this server."))}, message.Fields, name)
		assert.Eventually(t, func() bool {
			_, err := tt.client.client.Do(t.Context(), newReq(hotline.TranKeepAlive))
			return err != nil
		}, 5*time.Second, 20*time.Millisecond, "%s: still connected", name)
	}

	watcher.waitFor(hotline.TranNotifyDeleteUser)
	assert.Equal(t, []string{"watcher"}, userNames(t, watcher))
	watcher.mu.Lock()
	for _, tr := range watcher.incoming {
		assert.NotEqual(t, "bad", string(tr.Field(hotline.FieldUserName).Data), "others were shown the banned name")
	}
	watcher.mu.Unlock()

	_, err := hotline.Dial(t.Context(), s.addr, hotline.Config{Login: "guest", Logger: NewTestLogger()})
	var refused *hotline.ReplyError
	require.ErrorAs(t, err, &refused)
	assert.Contains(t, refused.Error(), "You are permanently banned on this server.")
}

// The text of a post is followed by one line ending and the separator, whatever the text ends in.
func TestE2E_MessageBoardPostLayout(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2ENamed(t, s.addr, "Al", e2eAdminLogin, e2eAdminPass)
	for _, text := range []string{"one line", "two\rlines", "ends in cr\r", "\rstarts with cr", ""} {
		require.False(t, isError(c.roundTrip(newReq(hotline.TranOldPostNews, hotline.NewField(hotline.FieldData, []byte(text))))))
		posted := c.waitFor(hotline.TranNewMsg)
		post := string(posted.Field(hotline.FieldData).Data)
		assert.Regexp(t, `^From Al \(\w{3}\d\d \d\d:\d\d\):\r\r`+text+`\r_{58}\r$`, post)
		reply := c.roundTrip(newReq(hotline.TranGetMsgs))
		board := string(reply.Field(hotline.FieldData).Data)
		assert.True(t, strings.HasPrefix(board, post), "%q", board)
	}
}

func TestAccessFlags(t *testing.T) {
	without := func(bits hotline.AccessBitmap, a hotline.Access) hotline.AccessBitmap {
		var bit hotline.AccessBitmap
		bit.Set(a)
		bits[a/8] &^= bit[a/8]
		return bits
	}
	full := hotline.AccessBitmap{0xff, 0xf3, 0xcf, 0xef, 0xff, 0x80} // an administrator's on 1.9.1
	require.Equal(t, full, allAccess)
	noAgreement := full
	noAgreement.Set(hotline.AccessNoAgreement)
	var unused hotline.AccessBitmap
	unused.Set(hotline.AccessCloseChat)

	for name, tt := range map[string]struct {
		access hotline.AccessBitmap
		want   hotline.UserFlags
	}{
		"everything":                   {full, 18},
		"everything, and no agreement": {noAgreement, 18},
		"all but broadcasting":         {without(full, hotline.AccessBroadcast), 2},
		"all but disconnecting users":  {without(full, hotline.AccessDisconUser), 0},
		"nothing":                      {hotline.AccessBitmap{}, 32},
		"only an unused permission":    {unused, 0},
	} {
		t.Run(name, func(t *testing.T) {
			// The flags replace those of the account's earlier permissions, and leave the others.
			cc := &ClientConn{Flags: 2 | 16 | 32}
			cc.SetFlag(hotline.UserFlagAway, true)
			cc.SetAccount(&Account{Access: tt.access})
			cc.updateAccessFlags()
			assert.Equal(t, tt.want|hotline.UserFlagAway, cc.GetFlags())
		})
	}
}

// 1.9.1 sends the automatic response alone when the user also refuses the request. Mobius sends
// the refusal too, or the sender could not tell that nothing was delivered.
func TestE2E_AutomaticResponse(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	bob := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	toBob := hotline.NewField(hotline.FieldUserID, findUserID(t, alice.roundTrip(newReq(hotline.TranGetUserNameList)), "bob").Bytes())
	setOptions := func(options byte) {
		require.NoError(t, bob.client.Send(t.Context(), newReq(hotline.TranSetClientUserInfo,
			hotline.NewField(hotline.FieldOptions, []byte{0, options}),
			hotline.NewField(hotline.FieldAutomaticResponse, []byte("away")))))
		bob.roundTrip(newReq(hotline.TranKeepAlive))
	}
	// next returns the text and option of the next message to alice.
	next := func() (string, []byte) {
		msg := alice.waitFor(hotline.TranServerMsg)
		assert.Equal(t, "bob", string(msg.Field(hotline.FieldUserName).Data))
		return string(msg.Field(hotline.FieldData).Data), msg.Field(hotline.FieldOptions).Data
	}
	var chatID hotline.Field
	requests := []struct {
		name, refusal string
		pushed        hotline.TranType
		send          func()
	}{
		{"message", "bob does not accept private messages.", hotline.TranServerMsg, func() {
			require.False(t, isError(alice.roundTrip(newReq(hotline.TranSendInstantMsg, toBob,
				hotline.NewField(hotline.FieldData, []byte("hi")), hotline.NewField(hotline.FieldOptions, []byte{0, 1})))))
		}},
		{"new chat", "bob does not accept private chats.", hotline.TranInviteToChat, func() {
			reply := alice.roundTrip(newReq(hotline.TranInviteNewChat, toBob))
			require.False(t, isError(reply))
			chatID = *reply.Field(hotline.FieldChatID)
		}},
		{"existing chat", "bob does not accept private chats.", hotline.TranInviteToChat, func() {
			require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranInviteToChat, toBob, chatID)))
		}},
	}
	setOptions(4)
	for _, r := range requests {
		t.Run(r.name, func(t *testing.T) {
			r.send()
			bob.waitFor(r.pushed)
			text, option := next()
			assert.Equal(t, "away", text)
			assert.Equal(t, []byte{0, 4}, option)
		})
	}
	// One who refuses and answers automatically: the answer alone, as on Hotline Server 1.9.1.
	setOptions(7)
	for _, r := range requests {
		t.Run(r.name+", refused and answered", func(t *testing.T) {
			r.send()
			text, option := next()
			assert.Equal(t, "away", text)
			assert.Equal(t, []byte{0, 4}, option)
		})
	}
	setOptions(3)
	for _, r := range requests {
		t.Run(r.name+", refused", func(t *testing.T) {
			r.send()
			text, option := next()
			assert.Equal(t, r.refusal, text)
			refused := []byte{0, 2} // a message
			if r.pushed == hotline.TranInviteToChat {
				refused = []byte{0, 3} // a chat
			}
			assert.Equal(t, refused, option)
		})
	}
	assert.NotContains(t, alice.received(), hotline.TranServerMsg.String(), "one answer to each request")
}

func TestE2E_AccountNameChangesAtOnce(t *testing.T) {
	s := startE2EServer(t)
	var own hotline.AccessBitmap
	own.Set(hotline.AccessAnyName)
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("fixed", "Fixed", "", hotline.AccessBitmap{})))
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("free", "Free", "", own)))
	admin := connectE2ENamed(t, s.addr, "admin", e2eAdminLogin, e2eAdminPass)
	connectE2ENamed(t, s.addr, "wanted", "fixed", "")
	connectE2ENamed(t, s.addr, "chosen", "free", "")
	require.ElementsMatch(t, []string{"admin", "Fixed", "chosen"}, userNames(t, admin))
	set := func(login, name string, access hotline.AccessBitmap) {
		require.False(t, isError(admin.roundTrip(newReq(hotline.TranSetUser,
			hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte(login))),
			hotline.NewField(hotline.FieldUserPassword, []byte{0}),
			hotline.NewField(hotline.FieldUserName, []byte(name)),
			hotline.NewField(hotline.FieldUserAccess, access[:])))))
	}

	set("fixed", "Renamed", hotline.AccessBitmap{})
	assert.ElementsMatch(t, []string{"admin", "Renamed", "chosen"}, userNames(t, admin))
	set("free", "Freed", own)
	assert.ElementsMatch(t, []string{"admin", "Renamed", "chosen"}, userNames(t, admin), "a name of the user's own stays")
	set("free", "Freed", hotline.AccessBitmap{})
	assert.ElementsMatch(t, []string{"admin", "Renamed", "Freed"}, userNames(t, admin), "until they lose the right to it")
}

// newsThread is a category with these articles:
//
//	1 Parent
//	   3 Reply
//	      4 Reply to the reply
//	   5 Second reply
//	2 Other
func newsThread(t *testing.T) *ThreadedNewsYAML {
	t.Helper()
	tn := newTestThreadedNews(t)
	require.NoError(t, tn.CreateGrouping(nil, "Thread", newsCategory))
	for _, parent := range []uint32{0, 0, 1, 3, 1} {
		require.NoError(t, tn.PostArticle([]string{"Thread"}, parent, NewsArticle{Title: "t"}))
	}
	return tn
}

// newsLinks returns each article's parent, first reply, previous and next article.
func newsLinks(tn *ThreadedNewsYAML) map[uint32][4]uint32 {
	links := map[uint32][4]uint32{}
	for id, a := range tn.NewsItem([]string{"Thread"}).Articles {
		for i, link := range [][4]byte{a.ParentArt, a.FirstChildArt, a.PrevArt, a.NextArt} {
			l := links[id]
			l[i] = binary.BigEndian.Uint32(link[:])
			links[id] = l
		}
	}
	return links
}

func TestDeleteArticleWithReplies(t *testing.T) {
	// parent, first reply, previous and next: the last two among the articles with the same parent
	posted := map[uint32][4]uint32{1: {0, 3, 0, 2}, 2: {0, 0, 1, 0}, 3: {1, 4, 0, 5}, 4: {3, 0, 0, 0}, 5: {1, 0, 3, 0}}
	for _, tt := range []struct {
		name      string
		delete    uint32
		recursive bool
		want      map[uint32][4]uint32
	}{
		{"whole thread", 1, true, map[uint32][4]uint32{2: {}}},
		{"part of a thread", 3, true, map[uint32][4]uint32{1: {0, 5, 0, 2}, 2: {0, 0, 1, 0}, 5: {1, 0, 0, 0}}},
		// The first reply takes the parent's place, and the other reply becomes a reply to it.
		{"parent only", 1, false, map[uint32][4]uint32{2: {0, 0, 3, 0}, 3: {0, 4, 0, 2}, 4: {3, 0, 0, 5}, 5: {3, 0, 4, 0}}},
		{"middle only", 3, false, map[uint32][4]uint32{1: {0, 4, 0, 2}, 2: {0, 0, 1, 0}, 4: {1, 0, 0, 5}, 5: {1, 0, 4, 0}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tn := newsThread(t)
			require.Equal(t, posted, newsLinks(tn))
			require.NoError(t, tn.DeleteArticle([]string{"Thread"}, tt.delete, tt.recursive))
			assert.Equal(t, tt.want, newsLinks(tn))
			require.NoError(t, tn.Reload())
			assert.Equal(t, tt.want, newsLinks(tn), "saved")
		})
	}

	t.Run("failed save", func(t *testing.T) {
		tn := newsThread(t)
		tn.filePath = filepath.Join(t.TempDir(), "missing", "news.yaml")
		require.Error(t, tn.DeleteArticle([]string{"Thread"}, 1, true))
		assert.Equal(t, posted, newsLinks(tn))
	})
}

func TestE2E_DeleteArticleWithReplies(t *testing.T) {
	// Integers may be sent in 1, 2 or 4 bytes.
	for _, width := range []int{1, 2, 4} {
		recurse, article := u32(1)[4-width:], u32(1)[4-width:]
		s := startE2EServer(t)
		c := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)
		require.False(t, isError(c.roundTrip(newReq(hotline.TranNewNewsCat, hotline.NewField(hotline.FieldNewsCatName, []byte("Thread"))))))
		path := hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath("Thread"))
		for _, parent := range []uint32{0, 1} {
			require.False(t, isError(c.roundTrip(newReq(hotline.TranPostNewsArt, path,
				hotline.NewField(hotline.FieldNewsArtID, u32(parent)),
				hotline.NewField(hotline.FieldNewsArtTitle, []byte("t")),
				hotline.NewField(hotline.FieldNewsArtDataFlav, []byte("text/plain")),
				hotline.NewField(hotline.FieldNewsArtData, []byte("b"))))))
		}
		require.False(t, isError(c.roundTrip(newReq(hotline.TranDelNewsArt, path,
			hotline.NewField(hotline.FieldNewsArtID, article),
			hotline.NewField(hotline.FieldNewsArtRecurseDel, recurse)))))
		list, err := s.srv.ThreadedNewsMgr.ListArticles([]string{"Thread"})
		require.NoError(t, err)
		assert.Empty(t, list.Articles, "%x", recurse)
	}
}

// The texts are the replies of Hotline Server 1.9.1 to the same requests, byte for byte: \xd2 and
// \xd3 are the curly quotation marks of Mac Roman.
func TestE2E_OriginalErrorTexts(t *testing.T) {
	s := startE2EServer(t)
	admin := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)

	field := func(kind hotline.FieldType, text string) hotline.Field { return hotline.NewField(kind, []byte(text)) }
	file := func(name string) hotline.Field { return field(hotline.FieldFileName, name) }
	in := func(folder string) hotline.Field {
		return hotline.NewField(hotline.FieldFilePath, encodeFilePath(folder))
	}
	to := func(folder string) hotline.Field {
		return hotline.NewField(hotline.FieldFileNewPath, encodeFilePath(folder))
	}
	login := func(name string) hotline.Field {
		return hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte(name)))
	}
	news := func(path ...string) hotline.Field {
		return hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath(path...))
	}
	article := hotline.NewField(hotline.FieldNewsArtID, u32(9999))
	size := hotline.NewField(hotline.FieldTransferSize, u32(10))
	count := hotline.NewField(hotline.FieldFolderItemCount, []byte{0, 1})
	nobody := hotline.NewField(hotline.FieldUserID, []byte{3, 231})

	for _, name := range []string{"Loop", "Taken", "drop box"} {
		require.False(t, isError(admin.roundTrip(newReq(hotline.TranNewFolder, file(name)))))
	}
	require.False(t, isError(admin.roundTrip(newReq(hotline.TranNewFolder, file("Taken"), in("Loop")))))
	require.NoError(t, s.srv.FS.WriteFile(filepath.Join(s.srv.Config.FileRoot, "doc.txt"), []byte("x"), 0644))

	for _, tc := range []struct {
		name   string
		kind   hotline.TranType
		fields []hotline.Field
		want   string
	}{
		{"list a missing folder", hotline.TranGetFileNameList, []hotline.Field{in("nope")}, "Cannot get file list because the specified folder could not be found."},
		{"info", hotline.TranGetFileInfo, []hotline.Field{file("nope")}, "Cannot get info because there is no file/folder named \xd2nope\xd3."},
		{"rename", hotline.TranSetFileInfo, []hotline.Field{file("nope"), field(hotline.FieldFileNewName, "x")}, "Cannot set info because there is no file/folder named \xd2nope\xd3."},
		{"rename onto another", hotline.TranSetFileInfo, []hotline.Field{file("Loop"), field(hotline.FieldFileNewName, "Taken")}, "Cannot set info for \xd2Loop\xd3:\rA file or folder with the specified name already exists.\rID 4/115 [-48]"},
		{"delete", hotline.TranDeleteFile, []hotline.Field{file("nope")}, "Cannot delete \xd2nope\xd3 because it does not exist or cannot be found."},
		{"move", hotline.TranMoveFile, []hotline.Field{file("nope"), to("Loop")}, "Cannot move because there is no file/folder named \xd2nope\xd3."},
		{"move to a missing folder", hotline.TranMoveFile, []hotline.Field{file("Taken"), to("nope")}, "Cannot move \xd2Taken\xd3 because the destination folder could not be found."},
		{"move onto another", hotline.TranMoveFile, []hotline.Field{file("Taken"), to("Loop")}, "Cannot move \xd2Taken\xd3 because there is already a file/folder in the destination folder with the same name."},
		{"move into itself", hotline.TranMoveFile, []hotline.Field{file("Loop"), to("Loop")}, "Cannot move \xd2Loop\xd3 into itself or into a subfolder of itself."},
		{"move into its subfolder", hotline.TranMoveFile, []hotline.Field{file("Loop"), to("Loop/Taken")}, "Cannot move \xd2Loop\xd3 into itself or into a subfolder of itself."},
		{"new folder with a taken name", hotline.TranNewFolder, []hotline.Field{file("Taken")}, "Cannot create folder \xd2Taken\xd3 because there is already a file or folder with that name."},
		{"new folder without a name", hotline.TranNewFolder, []hotline.Field{file("")}, "Cannot create folder \xd2\xd3 because there is already a file or folder with that name."},
		{"new folder in a missing folder", hotline.TranNewFolder, []hotline.Field{file("x"), in("nope")}, "Cannot create folder \xd2x\xd3 because the enclosing folder could not be found."},
		{"alias of a missing file", hotline.TranMakeFileAlias, []hotline.Field{file("nope"), to("Loop")}, "Cannot make alias because there is no file/folder named \xd2nope\xd3."},
		{"alias onto another", hotline.TranMakeFileAlias, []hotline.Field{file("Taken"), to("Loop")}, "Cannot make alias of \xd2Taken\xd3 because there is already a file/folder in the destination folder with the same name."},
		{"download", hotline.TranDownloadFile, []hotline.Field{file("nope")}, "Cannot download because there is no file named \xd2nope\xd3."},
		{"download a folder", hotline.TranDownloadFldr, []hotline.Field{file("nope")}, "Cannot download because there is no folder named \xd2nope\xd3."},
		{"download a file as a folder", hotline.TranDownloadFldr, []hotline.Field{file("doc.txt")}, "Cannot download because there is no folder named \xd2doc.txt\xd3."},
		{"upload over another", hotline.TranUploadFile, []hotline.Field{file("doc.txt"), size}, "Cannot accept upload because there is already a file named \xd2doc.txt\xd3. Try choosing a different name."},
		{"resume a whole file", hotline.TranUploadFile, []hotline.Field{file("doc.txt"), hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 1})}, "Cannot resume upload of the file \xd2doc.txt\xd3 because it is already fully transfered."},
		{"upload to a missing folder", hotline.TranUploadFile, []hotline.Field{file("x"), in("nope"), size}, "Cannot accept upload of the file \xd2x\xd3 because the specified folder could not be found."},
		{"upload a folder to a missing folder", hotline.TranUploadFldr, []hotline.Field{file("x"), in("nope"), size, count}, "Cannot accept upload of the folder \xd2x\xd3 because the specified folder could not be found."},
		{"open an account", hotline.TranGetUser, []hotline.Field{field(hotline.FieldUserLogin, "nope")}, "No account with login \xd2nope\xd3."},
		{"modify an account", hotline.TranSetUser, []hotline.Field{login("nope")}, "No account with login \xd2nope\xd3."},
		{"delete an account", hotline.TranDeleteUser, []hotline.Field{login("nope")}, "No account with login \xd2nope\xd3."},
		{"create a taken account", hotline.TranNewUser, []hotline.Field{login("guest")}, "Cannot create account \xd2guest\xd3 because there is already an account with that login."},
		{"create an account without a login", hotline.TranNewUser, []hotline.Field{login("")}, "Cannot create account \xd2\xd3 because there is already an account with that login."},
		{"client info", hotline.TranGetClientInfoText, []hotline.Field{nobody}, "Cannot get info for the specified client because it does not exist."},
		{"bundle with a taken name", hotline.TranNewNewsFldr, []hotline.Field{file("TestBundle")}, "Cannot create news bundle \xd2TestBundle\xd3 because there is already an item or bundle with that name."},
		{"bundle in a category", hotline.TranNewNewsFldr, []hotline.Field{file("x"), news("TestCat")}, "Cannot create news bundle \xd2x\xd3 because the enclosing bundle could not be found."},
		{"category with a taken name", hotline.TranNewNewsCat, []hotline.Field{field(hotline.FieldNewsCatName, "TestCat")}, "Cannot create news category \xd2TestCat\xd3 because there is already an item or bundle with that name."},
		{"category in a missing bundle", hotline.TranNewNewsCat, []hotline.Field{field(hotline.FieldNewsCatName, "x"), news("nope")}, "Cannot create news category \xd2x\xd3 because the enclosing bundle could not be found."},
		{"delete a missing item", hotline.TranDelNewsItem, []hotline.Field{news("nope")}, "Cannot delete news item because it could not be found."},
		{"delete a missing article", hotline.TranDelNewsArt, []hotline.Field{news("TestCat"), article}, "Cannot delete article because an invalid category or item was specified."},
		{"delete an article in a bundle", hotline.TranDelNewsArt, []hotline.Field{news("TestBundle"), article}, "Cannot delete article because the specified category could not be found."},
		{"read a missing article", hotline.TranGetNewsArtData, []hotline.Field{news("TestCat"), article}, "Cannot get article data because an invalid category was specified."},
		{"post in a missing category", hotline.TranPostNewsArt, []hotline.Field{news("nope"), hotline.NewField(hotline.FieldNewsArtID, u32(0))}, "Cannot post article because the specified category could not be found."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireError(t, tc.want, admin.roundTrip(newReq(tc.kind, tc.fields...)))
		})
	}

	t.Run("a user who is gone", func(t *testing.T) {
		assert.False(t, isError(admin.roundTrip(newReq(hotline.TranDisconnectUser, nobody))))
		assert.False(t, isError(admin.roundTrip(newReq(hotline.TranDisconnectUser, hotline.NewField(hotline.FieldUserID, []byte{1, 2, 3})))))
		chat := admin.roundTrip(newReq(hotline.TranInviteNewChat, nobody))
		require.False(t, isError(chat))
		assert.Len(t, chat.Field(hotline.FieldChatID).Data, 4)
	})

	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("powerless", "x", "", hotline.AccessBitmap{})))
	zed := connectE2ENamed(t, s.addr, "zed", "powerless", "")
	for kind, want := range map[hotline.TranType]string{
		hotline.TranInviteNewChat:     "You are not allowed to create a new chat.",
		hotline.TranGetClientInfoText: "You are not allowed to get client information.",
		hotline.TranUserBroadcast:     "You are not allowed to broadcast.",
		hotline.TranGetMsgs:           "You are not allowed to read news from the message board.",
		hotline.TranOldPostNews:       "You are not allowed to post news to the message board.",
		hotline.TranGetUser:           "You are not allowed to get account information.",
		hotline.TranListUsers:         "You are not allowed to administer accounts.",
		hotline.TranSetUser:           "You are not allowed to modify account information.",
		hotline.TranUpdateUser:        "You are not allowed to modify account information.",
		hotline.TranGetNewsArtData:    "You are not allowed to read articles.",
		hotline.TranPostNewsArt:       "You are not allowed to post articles.",
		hotline.TranDelNewsArt:        "You are not allowed to delete articles.",
		hotline.TranNewNewsFldr:       "You are not allowed to create news bundles.",
	} {
		requireError(t, want, zed.roundTrip(newReq(kind)))
	}
	requireError(t, "You are not allowed to delete news bundles.", zed.roundTrip(newReq(hotline.TranDelNewsItem, news("TestBundle"))))
	requireError(t, "Cannot delete news item because it could not be found.", zed.roundTrip(newReq(hotline.TranDelNewsItem, news("nope"))))
	requireError(t, "You are not allowed set comments for files.",
		zed.roundTrip(newReq(hotline.TranSetFileInfo, file("doc.txt"), field(hotline.FieldFileComment, "x"))))
	requireError(t, "You are not allowed to rename drop boxes.",
		zed.roundTrip(newReq(hotline.TranSetFileInfo, file("drop box"), field(hotline.FieldFileNewName, "x"))))
}
