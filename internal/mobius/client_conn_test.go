package mobius

import (
	"bufio"
	"bytes"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

type mockAccountMgr struct {
	accounts map[string]*Account
}

func (m *mockAccountMgr) Create(account Account) error                  { return nil }
func (m *mockAccountMgr) Update(account Account, newLogin string) error { return nil }
func (m *mockAccountMgr) Get(login string) *Account                     { return m.accounts[login] }
func (m *mockAccountMgr) List() []Account                               { return nil }
func (m *mockAccountMgr) Delete(login string) error                     { return nil }

func TestClientConn_IP(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		wantIP     string
	}{
		{
			name:       "extracts IP from host:port",
			remoteAddr: "192.168.1.1:12345",
			wantIP:     "192.168.1.1",
		},
		{
			name:       "extracts IPv6 address",
			remoteAddr: "[::1]:12345",
			wantIP:     "::1",
		},
		{
			name:       "returns empty string for missing port",
			remoteAddr: "192.168.1.1",
			wantIP:     "",
		},
		{
			name:       "returns empty string for empty RemoteAddr",
			remoteAddr: "",
			wantIP:     "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := &ClientConn{RemoteAddr: tt.remoteAddr}
			assert.Equal(t, tt.wantIP, cc.IP())
		})
	}
}

func TestClientConn_FileRoot(t *testing.T) {
	configDir := t.TempDir()
	absoluteAccountRoot := t.TempDir()
	absoluteServerRoot := t.TempDir()
	resolveFromConfigDir := func(fileRoot string) string {
		if filepath.IsAbs(fileRoot) {
			return fileRoot
		}
		return filepath.Join(configDir, fileRoot)
	}
	relativeConfigDir := "config"
	resolveFromRelativeConfigDir := func(fileRoot string) string {
		if filepath.IsAbs(fileRoot) {
			return fileRoot
		}
		return filepath.Join(relativeConfigDir, fileRoot)
	}

	tests := []struct {
		name            string
		accountFileRoot string
		serverFileRoot  string
		resolver        func(string) string
		want            string
	}{
		{
			name:            "returns absolute account FileRoot when set",
			accountFileRoot: absoluteAccountRoot,
			serverFileRoot:  absoluteServerRoot,
			resolver:        resolveFromConfigDir,
			want:            absoluteAccountRoot,
		},
		{
			name:            "resolves relative account FileRoot with configured resolver",
			accountFileRoot: "Users/alice/Files",
			serverFileRoot:  absoluteServerRoot,
			resolver:        resolveFromConfigDir,
			want:            filepath.Join(configDir, "Users/alice/Files"),
		},
		{
			name:            "keeps relative account FileRoot verbatim without resolver",
			accountFileRoot: "Users/alice/Files",
			serverFileRoot:  "Files",
			want:            "Users/alice/Files",
		},
		{
			name:            "falls back to server Config FileRoot",
			accountFileRoot: "",
			serverFileRoot:  absoluteServerRoot,
			resolver:        resolveFromConfigDir,
			want:            absoluteServerRoot,
		},
		{
			name:            "does not resolve inherited relative Config FileRoot twice",
			accountFileRoot: "",
			serverFileRoot:  filepath.Join(relativeConfigDir, "Files"),
			resolver:        resolveFromRelativeConfigDir,
			want:            filepath.Join(relativeConfigDir, "Files"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			account := &Account{FileRoot: tt.accountFileRoot}
			server := &Server{Config: Config{FileRoot: tt.serverFileRoot}}
			if tt.resolver != nil {
				WithAccountFileRootResolver(tt.resolver)(server)
			}
			cc := &ClientConn{
				Account: account,
				Server:  server,
			}
			assert.Equal(t, tt.want, cc.FileRoot())
			assert.Equal(t, tt.accountFileRoot, account.FileRoot, "resolving must not mutate the account")
		})
	}
}

func TestClientConn_Authenticate(t *testing.T) {
	password := []byte("secret123")
	hash, err := bcrypt.GenerateFromPassword(password, bcrypt.MinCost)
	require.NoError(t, err)

	mgr := &mockAccountMgr{
		accounts: map[string]*Account{
			"admin": {Login: "admin", Password: string(hash)},
		},
	}

	tests := []struct {
		name     string
		login    string
		password []byte
		want     bool
	}{
		{
			name:     "valid credentials return true",
			login:    "admin",
			password: password,
			want:     true,
		},
		{
			name:     "wrong password returns false",
			login:    "admin",
			password: []byte("wrongpassword"),
			want:     false,
		},
		{
			name:     "nonexistent login returns false",
			login:    "nobody",
			password: password,
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := &ClientConn{
				Server: &Server{AccountManager: mgr},
			}
			assert.Equal(t, tt.want, cc.Authenticate(tt.login, tt.password))
		})
	}
}

func TestClientConn_Authorize(t *testing.T) {
	tests := []struct {
		name    string
		account *Account
		access  hotline.Access
		want    bool
	}{
		{
			name:    "returns false when Account is nil",
			account: nil,
			access:  hotline.AccessDeleteFile,
			want:    false,
		},
		{
			name: "returns true when access bit is set",
			account: func() *Account {
				a := &Account{}
				a.Access.Set(hotline.AccessUploadFile)
				return a
			}(),
			access: hotline.AccessUploadFile,
			want:   true,
		},
		{
			name:    "returns false when access bit is not set",
			account: &Account{},
			access:  hotline.AccessDownloadFile,
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := &ClientConn{Account: tt.account}
			assert.Equal(t, tt.want, cc.Authorize(tt.access))
		})
	}
}

func TestClientConn_NewReply(t *testing.T) {
	tests := []struct {
		name     string
		clientID hotline.ClientID
		tranID   uint32
		fields   []hotline.Field
	}{
		{
			name:     "reply with no fields",
			clientID: hotline.ClientID(1),
			tranID:   0x05,
			fields:   nil,
		},
		{
			name:     "reply with fields",
			clientID: hotline.ClientID(2),
			tranID:   0x0A,
			fields:   []hotline.Field{hotline.NewField(hotline.FieldError, []byte("test"))},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := &ClientConn{ID: tt.clientID}
			tran := &Transaction{ID: tt.tranID}

			reply := cc.NewReply(tran, tt.fields...)

			assert.Equal(t, true, reply.IsReply)
			assert.Equal(t, tt.tranID, reply.ID)
			assert.Equal(t, tt.clientID, reply.ClientID)
			assert.Equal(t, tt.fields, reply.Fields)
		})
	}
}

func TestClientConn_NewErrReply(t *testing.T) {
	tests := []struct {
		name     string
		clientID hotline.ClientID
		tranID   uint32
		errMsg   string
	}{
		{
			name:     "returns error transaction",
			clientID: hotline.ClientID(1),
			tranID:   0x01,
			errMsg:   "access denied",
		},
		{
			name:     "returns error with empty message",
			clientID: hotline.ClientID(3),
			tranID:   0x02,
			errMsg:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := &ClientConn{ID: tt.clientID}
			tran := &Transaction{ID: tt.tranID}

			result := cc.NewErrReply(tran, tt.errMsg)

			require.Len(t, result, 1)
			errReply := result[0]

			assert.Equal(t, true, errReply.IsReply)
			assert.Equal(t, tt.tranID, errReply.ID)
			assert.Equal(t, tt.clientID, errReply.ClientID)
			assert.Equal(t, uint32(1), errReply.ErrorCode)

			require.Len(t, errReply.Fields, 1)
			assert.Equal(t, hotline.FieldError, errReply.Fields[0].Type)
			assert.Equal(t, []byte(tt.errMsg), errReply.Fields[0].Data)
		})
	}
}

func TestClientConn_NotifyOthers(t *testing.T) {
	tests := []struct {
		name        string
		selfID      hotline.ClientID
		otherConns  []*ClientConn
		wantCount   int
		wantClients []hotline.ClientID
	}{
		{
			name:   "sends to other clients, excludes self",
			selfID: hotline.ClientID(1),
			otherConns: []*ClientConn{
				{ID: hotline.ClientID(1)},
				{ID: hotline.ClientID(2)},
				{ID: hotline.ClientID(3)},
			},
			wantCount:   2,
			wantClients: []hotline.ClientID{2, 3},
		},
		{
			name:   "returns nil when only self is connected",
			selfID: hotline.ClientID(1),
			otherConns: []*ClientConn{
				{ID: hotline.ClientID(1)},
			},
			wantCount:   0,
			wantClients: nil,
		},
		{
			name:        "returns nil when no clients are connected",
			selfID:      hotline.ClientID(1),
			otherConns:  []*ClientConn{},
			wantCount:   0,
			wantClients: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockMgr := &MockClientMgr{}
			mockMgr.On("List").Return(tt.otherConns)

			cc := &ClientConn{
				ID:     tt.selfID,
				Server: &Server{ClientMgr: mockMgr},
			}

			tran := NewTransaction(hotline.TranChatSend, hotline.ClientID(0), hotline.NewField(hotline.FieldError, []byte("test")))
			result := cc.NotifyOthers(tran)

			assert.Len(t, result, tt.wantCount)

			if tt.wantClients != nil {
				var gotIDs []hotline.ClientID
				for _, r := range result {
					gotIDs = append(gotIDs, r.ClientID)
				}
				assert.Equal(t, tt.wantClients, gotIDs)
			}

			mockMgr.AssertExpectations(t)
		})
	}
}

func TestClientConn_String(t *testing.T) {
	cc := &ClientConn{
		UserName:              []byte("TestUser"),
		RemoteAddr:            "192.168.1.10:54321",
		Account:               &Account{Name: "Test Account", Login: "testlogin"},
		ClientFileTransferMgr: NewClientFileTransferMgr(),
	}

	result := cc.String()

	// The method replaces \n with \r
	assert.Contains(t, result, "TestUser")
	assert.Contains(t, result, "Test Account")
	assert.Contains(t, result, "testlogin")
	assert.Contains(t, result, "Address:    192.168.1.10\r")
	assert.Contains(t, result, "None.")
	assert.NotContains(t, result, "\n", "all newlines should be replaced with carriage returns")
	assert.Contains(t, result, "\r")
}

func TestClientConn_Disconnect(t *testing.T) {
	t.Run("removes client and closes connection", func(t *testing.T) {
		mockMgr := &MockClientMgr{}
		mockMgr.On("Delete", hotline.ClientID(1)).Return()
		mockMgr.On("List").Return([]*ClientConn{})

		cc := &ClientConn{
			ID:         hotline.ClientID(1),
			Connection: &nopCloserRWC{Buffer: &bytes.Buffer{}},
			Server: &Server{
				ClientMgr: mockMgr,
				Logger:    NewTestLogger(),
			},
		}

		cc.Disconnect()

		mockMgr.AssertCalled(t, "Delete", hotline.ClientID(1))
	})

	t.Run("notifies other clients", func(t *testing.T) {
		peer2 := &ClientConn{ID: hotline.ClientID(2)}
		peer3 := &ClientConn{ID: hotline.ClientID(3)}

		mockMgr := &MockClientMgr{}
		mockMgr.On("Delete", hotline.ClientID(1)).Return()
		mockMgr.On("List").Return([]*ClientConn{
			{ID: hotline.ClientID(1)},
			peer2,
			peer3,
		})
		mockMgr.On("Get", hotline.ClientID(2)).Return(peer2)
		mockMgr.On("Get", hotline.ClientID(3)).Return(peer3)

		cc := &ClientConn{
			ID:         hotline.ClientID(1),
			Connection: &nopCloserRWC{Buffer: &bytes.Buffer{}},
			Server: &Server{
				ClientMgr: mockMgr,
				Logger:    NewTestLogger(),
			},
		}

		cc.Disconnect()

		assert.Len(t, peer2.sendCh, 1)
		assert.Len(t, peer3.sendCh, 1)
		mockMgr.AssertExpectations(t)
	})
}

func TestClientConn_handleTransaction(t *testing.T) {
	t.Run("dispatches to registered handler", func(t *testing.T) {
		mockMgr := &MockClientMgr{}

		cc := &ClientConn{
			ID:      hotline.ClientID(1),
			Account: &Account{},
			Logger:  NewTestLogger(),
			Server: &Server{
				ClientMgr: mockMgr,
				handlers: map[hotline.TranType]HandlerFunc{
					hotline.TranChatSend: func(cc *ClientConn, t *Transaction) []Transaction {
						return []Transaction{cc.NewReply(t)}
					},
				},
			},
		}
		mockMgr.On("Get", hotline.ClientID(1)).Return(cc)

		cc.handleTransaction(NewTransaction(hotline.TranChatSend, hotline.ClientID(1)))

		assert.Len(t, cc.sendCh, 1)
		assert.Equal(t, 0, cc.IdleTime)
	})

	t.Run("keepalive does not reset idle time", func(t *testing.T) {
		mockMgr := &MockClientMgr{}

		cc := &ClientConn{
			ID:       hotline.ClientID(1),
			Account:  &Account{},
			IdleTime: 100,
			Logger:   NewTestLogger(),
			Server: &Server{
				ClientMgr: mockMgr,
				handlers: map[hotline.TranType]HandlerFunc{
					hotline.TranKeepAlive: func(cc *ClientConn, t *Transaction) []Transaction {
						return []Transaction{cc.NewReply(t)}
					},
				},
			},
		}
		mockMgr.On("Get", hotline.ClientID(1)).Return(cc)

		cc.handleTransaction(NewTransaction(hotline.TranKeepAlive, hotline.ClientID(1)))

		assert.Equal(t, 100, cc.IdleTime)
	})

	t.Run("non-keepalive clears away flag", func(t *testing.T) {
		peer := &ClientConn{ID: hotline.ClientID(1)}
		mockMgr := &MockClientMgr{}
		mockMgr.On("List").Return([]*ClientConn{peer})

		cc := &ClientConn{
			ID:       hotline.ClientID(1),
			Account:  &Account{},
			UserName: []byte("test"),
			Icon:     0,
			IdleTime: 50,
			Logger:   NewTestLogger(),
			Server: &Server{
				ClientMgr: mockMgr,
				handlers: map[hotline.TranType]HandlerFunc{
					hotline.TranChatSend: func(cc *ClientConn, t *Transaction) []Transaction {
						return nil
					},
				},
			},
		}
		cc.Flags.Set(hotline.UserFlagAway, true)

		cc.handleTransaction(NewTransaction(hotline.TranChatSend, hotline.ClientID(1)))

		assert.Equal(t, 0, cc.IdleTime)
		assert.False(t, cc.Flags.IsSet(hotline.UserFlagAway))
		// SendAll should have sent TranNotifyChangeUser
		assert.Greater(t, len(peer.sendCh), 0)
	})
}

func TestClientConn_SendAll(t *testing.T) {
	peers := []*ClientConn{
		{ID: hotline.ClientID(1)},
		{ID: hotline.ClientID(2)},
		{ID: hotline.ClientID(3)},
	}
	mockMgr := &MockClientMgr{}
	mockMgr.On("List").Return(peers)

	cc := &ClientConn{
		ID: hotline.ClientID(1),
		Server: &Server{
			ClientMgr: mockMgr,
		},
	}

	cc.SendAll(hotline.TranChatMsg, hotline.NewField(hotline.FieldData, []byte("hello")))

	for _, peer := range peers {
		assert.Len(t, peer.sendCh, 1)

		tran := <-peer.sendCh
		assert.Equal(t, peer.ID, tran.ClientID)
		assert.Equal(t, hotline.TranChatMsg, tran.Type)
	}

	mockMgr.AssertExpectations(t)
}

// closeRecorderRWC records whether Close was called.
type closeRecorderRWC struct {
	*bytes.Buffer
	closed bool
}

func (c *closeRecorderRWC) Close() error {
	c.closed = true
	return nil
}

// TestClientConn_writeLoop_ordering verifies that transactions are written to the connection in
// the order they were enqueued.
func TestClientConn_writeLoop_ordering(t *testing.T) {
	buf := &bytes.Buffer{}
	cc := &ClientConn{
		ID:         hotline.ClientID(1),
		Connection: &nopCloserRWC{Buffer: buf},
		Logger:     NewTestLogger(),
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		cc.writeLoop()
	}()

	const numTrans = 50
	for i := range numTrans {
		cc.Send(NewTransaction(hotline.TranChatMsg, cc.ID, hotline.NewField(hotline.FieldData, fmt.Appendf(nil, "msg-%03d", i))))
	}

	// Closing the queue stops writeLoop after it drains the remaining transactions.
	cc.closeSendQueue()
	<-done

	scanner := bufio.NewScanner(bytes.NewReader(buf.Bytes()))
	scanner.Split(hotline.TransactionScanner)

	var count int
	for scanner.Scan() {
		var tran Transaction
		err := tran.UnmarshalBinary(scanner.Bytes())
		require.NoError(t, err, "transaction %d is malformed", count)

		assert.Equal(t, fmt.Sprintf("msg-%03d", count), string(tran.Field(hotline.FieldData).Data))
		count++
	}
	require.NoError(t, scanner.Err())
	assert.Equal(t, numTrans, count)
}

// TestClientConn_writeLoop_noInterleaving verifies that concurrent senders cannot interleave bytes
// within the connection's transaction framing.
func TestClientConn_writeLoop_noInterleaving(t *testing.T) {
	buf := &bytes.Buffer{}
	cc := &ClientConn{
		ID:         hotline.ClientID(1),
		Connection: &nopCloserRWC{Buffer: buf},
		Logger:     NewTestLogger(),
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		cc.writeLoop()
	}()

	// Total sends must stay within sendQueueDepth so the queue cannot overflow even if writeLoop
	// has not started draining yet.
	const senders, transPerSender = 4, 10

	var wg sync.WaitGroup
	for s := range senders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range transPerSender {
				cc.Send(NewTransaction(hotline.TranChatMsg, cc.ID, hotline.NewField(hotline.FieldData, fmt.Appendf(nil, "sender-%d-msg-%d", s, i))))
			}
		}()
	}
	wg.Wait()

	cc.closeSendQueue()
	<-done

	scanner := bufio.NewScanner(bytes.NewReader(buf.Bytes()))
	scanner.Split(hotline.TransactionScanner)

	var count int
	for scanner.Scan() {
		var tran Transaction
		err := tran.UnmarshalBinary(scanner.Bytes())
		require.NoError(t, err, "transaction %d is malformed", count)
		assert.Equal(t, hotline.TranChatMsg, tran.Type)
		count++
	}
	require.NoError(t, scanner.Err())
	assert.Equal(t, senders*transPerSender, count)
}

// TestClientConn_Send_slowClientDisconnected verifies that a client whose send queue overflows has
// its connection closed and that subsequent sends are dropped without panicking.
func TestClientConn_Send_slowClientDisconnected(t *testing.T) {
	conn := &closeRecorderRWC{Buffer: &bytes.Buffer{}}
	cc := &ClientConn{
		ID:         hotline.ClientID(1),
		Connection: conn,
		Logger:     NewTestLogger(),
	}

	// No writeLoop is running, so the queue fills up after sendQueueDepth sends.
	for i := range sendQueueDepth + 1 {
		cc.Send(NewTransaction(hotline.TranChatMsg, cc.ID, hotline.NewField(hotline.FieldData, fmt.Appendf(nil, "msg-%d", i))))
	}

	assert.True(t, conn.closed, "connection should be closed when the send queue overflows")

	// Further sends must be silently dropped.
	cc.Send(NewTransaction(hotline.TranChatMsg, cc.ID))
}

// TestClientConn_SendDisconnectRace exercises concurrent Send and Disconnect calls.  Run with
// -race to detect data races and unsynchronized channel closes.
func TestClientConn_SendDisconnectRace(t *testing.T) {
	mockMgr := &MockClientMgr{}
	mockMgr.On("Delete", hotline.ClientID(1)).Return()
	mockMgr.On("List").Return([]*ClientConn{})

	cc := &ClientConn{
		ID:         hotline.ClientID(1),
		Connection: &nopCloserRWC{Buffer: &bytes.Buffer{}},
		Logger:     NewTestLogger(),
		Server: &Server{
			ClientMgr: mockMgr,
			Logger:    NewTestLogger(),
		},
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				cc.Send(NewTransaction(hotline.TranChatMsg, cc.ID, hotline.NewField(hotline.FieldData, fmt.Appendf(nil, "msg-%d", i))))
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		cc.Disconnect()
	}()

	wg.Wait()
}

func TestClientConn_incrementIdleTime(t *testing.T) {
	cc := &ClientConn{}

	// Increment until just below the idle threshold: not yet away.
	for i := 0; i < userIdleSeconds/idleCheckInterval; i++ {
		assert.False(t, cc.incrementIdleTime(idleCheckInterval))
	}
	assert.False(t, cc.IsFlagSet(hotline.UserFlagAway))

	// The increment that crosses the threshold marks the client away exactly once.
	assert.True(t, cc.incrementIdleTime(idleCheckInterval))
	assert.True(t, cc.IsFlagSet(hotline.UserFlagAway))
	assert.False(t, cc.incrementIdleTime(idleCheckInterval), "already-away client should not be marked away again")
}

func TestClientConn_clearIdleAndAway(t *testing.T) {
	cc := &ClientConn{IdleTime: 500}

	// Not away: idle timer resets, no notification needed.
	assert.False(t, cc.clearIdleAndAway())
	assert.Equal(t, 0, cc.IdleTime)

	// Away: flag clears and the caller is told to notify.
	cc.SetFlag(hotline.UserFlagAway, true)
	assert.True(t, cc.clearIdleAndAway())
	assert.False(t, cc.IsFlagSet(hotline.UserFlagAway))
	assert.False(t, cc.clearIdleAndAway(), "second clear should report no change")
}

// TestClientConn_sessionStateRace exercises concurrent access to the mutable session state through
// the accessor methods.  Run with -race.
func TestClientConn_sessionStateRace(t *testing.T) {
	cc := &ClientConn{}

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 100 {
				cc.SetUserName(fmt.Appendf(nil, "user-%d", i))
				_ = cc.GetUserName()
				cc.SetIcon([]byte{0, byte(i)})
				_ = cc.GetIcon()
				cc.SetAutoReply([]byte("brb"))
				_ = cc.GetAutoReply()
				cc.SetFlag(hotline.UserFlagRefusePM, i%2 == 1)
				_ = cc.IsFlagSet(hotline.UserFlagRefusePM)
				_ = cc.FlagBytes()
				_ = cc.incrementIdleTime(idleCheckInterval)
				_ = cc.clearIdleAndAway()
			}
		}()
	}
	wg.Wait()
}

// A client is not too slow for what one session may send it at once: as many transactions as the
// flood limit allows, on top of some that were waiting already.
func TestSendQueueHoldsAFloodLimitOfTransactions(t *testing.T) {
	cc := &ClientConn{} // nothing is written, so everything sent stays in the queue

	for range 2 * defaultMaxTransactionsPerMinute {
		cc.Send(Transaction{})
	}

	cc.sendMu.Lock()
	defer cc.sendMu.Unlock()
	assert.False(t, cc.sendClosed)
}
