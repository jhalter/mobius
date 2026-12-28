package mobius

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/text/encoding/charmap"
)

// scriptedConn is an io.ReadWriteCloser that serves a fixed script of bytes to the server (the
// handshake plus a login transaction) and captures everything the server writes back.  Reads are
// driven by handleNewConnection's main goroutine while writes come from the ClientConn.writeLoop
// goroutine, so the write buffer is mutex-protected for -race.
type scriptedConn struct {
	in  *bytes.Buffer
	mu  sync.Mutex
	out bytes.Buffer
}

func (c *scriptedConn) Read(p []byte) (int, error) { return c.in.Read(p) }

func (c *scriptedConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.Write(p)
}

func (c *scriptedConn) Close() error { return nil }

func (c *scriptedConn) written() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.out.Bytes())
}

// serializeTransaction renders a transaction to its wire bytes.
func serializeTransaction(t *testing.T, tran Transaction) []byte {
	t.Helper()
	var buf bytes.Buffer
	err := writeBinary(&buf, tran)
	require.NoError(t, err)
	return buf.Bytes()
}

// loginInput builds the byte script a client sends on connect: the handshake followed by a
// TranLogin transaction carrying the given credentials and optional extra fields.
func loginInput(t *testing.T, login, password string, extraFields ...hotline.Field) *bytes.Buffer {
	t.Helper()

	fields := append([]hotline.Field{
		hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte(login))),
		hotline.NewField(hotline.FieldUserPassword, hotline.Obfuscate([]byte(password))),
	}, extraFields...)

	buf := bytes.NewBuffer([]byte(hotline.ClientHandshake))
	request := NewTransaction(hotline.TranLogin, 0, fields...)
	request.ID = loginInputID
	buf.Write(serializeTransaction(t, request))
	return buf
}

const loginInputID uint32 = 7

// newLoginTestServer builds a Server wired with the minimum dependencies handleNewConnection needs
// to run a login to completion.
func newLoginTestServer(accounts map[string]*Account) *Server {
	return &Server{
		Config:         Config{Name: "Test Server"},
		Logger:         NewTestLogger(),
		Stats:          NewStats(),
		ClientMgr:      NewMemClientMgr(),
		AccountManager: &mockAccountMgr{accounts: accounts},
		Agreement:      bytes.NewReader([]byte("Welcome to the server")),
		TextEncoder:    charmap.Macintosh.NewEncoder(),
		TextDecoder:    charmap.Macintosh.NewDecoder(),
	}
}

// accountWithPassword returns an account whose stored password verifies against the given
// plaintext.  The server authenticates against the obfuscated bytes carried on the wire (login
// never de-obfuscates FieldUserPassword), and account creation hashes those same obfuscated bytes,
// so the stored hash must cover Obfuscate(password), not the plaintext.
func accountWithPassword(t *testing.T, login, password string, access ...hotline.Access) *Account {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword(hotline.Obfuscate([]byte(password)), bcrypt.MinCost)
	require.NoError(t, err)

	acc := &Account{Login: login, Name: login, Password: string(hash)}
	for _, a := range access {
		acc.Access.Set(a)
	}
	return acc
}

func TestServer_handleNewConnection_successfulLogin(t *testing.T) {
	srv := newLoginTestServer(map[string]*Account{
		"admin": accountWithPassword(t, "admin", "password"),
	})

	conn := &scriptedConn{in: loginInput(t, "admin", "password",
		hotline.NewField(hotline.FieldVersion, []byte{0, 0xc8}),
	)}

	err := srv.handleNewConnection(context.Background(), conn, "192.168.1.5:1234")
	require.NoError(t, err)

	// Wait for the writeLoop goroutine to flush the queued replies and exit.
	srv.connWG.Wait()

	out := conn.written()

	// The server must complete the handshake first.
	require.GreaterOrEqual(t, len(out), len(hotline.ServerHandshake))
	assert.Equal(t, []byte(hotline.ServerHandshake), out[:len(hotline.ServerHandshake)])

	// The login reply, user-access, and agreement transactions should all have been sent, so the
	// server name and agreement text land in the output stream.
	assert.Contains(t, string(out), "Test Server")
	assert.Contains(t, string(out), "Welcome to the server")

	// The connection should have been removed from the client manager on disconnect.
	assert.Empty(t, srv.ClientMgr.List())
}

func TestServer_handleNewConnection_replyMarkedLogin(t *testing.T) {
	for _, flag := range []byte{1, 2} {
		srv := newLoginTestServer(map[string]*Account{
			"alice": accountWithPassword(t, "alice", "password"),
		})
		presence := &stubPresence{}
		srv.Presence = presence
		conn := &scriptedConn{in: loginInput(t, "alice", "password")}
		conn.in.Bytes()[len(hotline.ClientHandshake)+1] = flag

		err := srv.handleNewConnection(t.Context(), conn, "192.0.2.1:1234")
		srv.connWG.Wait()
		assert.ErrorIs(t, err, errInvalidTransaction, "reply flag %d", flag)
		assert.Equal(t, []byte(hotline.ServerHandshake), conn.written())
		assert.Empty(t, presence.connected)
		assert.Zero(t, srv.Stats.Get(StatConnectionCounter))
	}
}

func TestServer_handleNewConnection_legacyLoginFlowNotifiesPresence(t *testing.T) {
	srv := newLoginTestServer(map[string]*Account{
		// AccessAnyName lets the client keep the name it supplied at login.
		"admin": accountWithPassword(t, "admin", "password", hotline.AccessAnyName),
	})
	presence := &stubPresence{}
	srv.Presence = presence

	// A username and an icon supplied in the login is the 1.2.3 login flow, which sets
	// the nickname immediately and fires the presence/notify block.
	conn := &scriptedConn{in: loginInput(t, "admin", "password",
		hotline.NewField(hotline.FieldUserName, []byte("Administrator")),
		hotline.NewField(hotline.FieldUserIconID, []byte{0, 128}),
	)}

	require.NoError(t, srv.handleNewConnection(context.Background(), conn, "172.16.0.9:4000"))
	srv.connWG.Wait()

	assert.Equal(t, []string{"admin"}, presence.connected)
	assert.Equal(t, []string{"admin:Administrator"}, presence.renamed)
	assert.Equal(t, []string{"admin:Administrator"}, presence.disconnected)
}

func TestServer_handleNewConnection_noAgreementAccess(t *testing.T) {
	srv := newLoginTestServer(map[string]*Account{
		"admin": accountWithPassword(t, "admin", "password", hotline.AccessNoAgreement),
	})

	conn := &scriptedConn{in: loginInput(t, "admin", "password",
		hotline.NewField(hotline.FieldVersion, []byte{0, 0xc8}),
	)}

	require.NoError(t, srv.handleNewConnection(context.Background(), conn, "10.0.0.1:5000"))
	srv.connWG.Wait()

	// Accounts with AccessNoAgreement never receive the agreement body.
	assert.NotContains(t, string(conn.written()), "Welcome to the server")
}

func TestServer_handleNewConnection_incorrectLogin(t *testing.T) {
	srv := newLoginTestServer(map[string]*Account{
		"admin": accountWithPassword(t, "admin", "password"),
	})

	presence := &stubPresence{}
	srv.Presence = presence

	conn := &scriptedConn{in: loginInput(t, "admin", "wrongpassword")}

	require.NoError(t, srv.handleNewConnection(context.Background(), conn, "192.168.1.5:1234"))
	srv.connWG.Wait()

	assertLoginRefused(t, conn, "Incorrect login.")
	assert.Empty(t, srv.ClientMgr.List())
	assert.Empty(t, presence.connected, "someone who never got in was reported online")
	assert.Empty(t, presence.disconnected)
}

func TestServer_handleNewConnection_bannedUsername(t *testing.T) {
	srv := newLoginTestServer(map[string]*Account{
		"baduser": accountWithPassword(t, "baduser", "password"),
	})
	ban := &stubBanMgr{usernameBanned: true}
	srv.BanList = ban

	conn := &scriptedConn{in: loginInput(t, "baduser", "password")}

	require.NoError(t, srv.handleNewConnection(context.Background(), conn, "1.2.3.4:9999"))
	srv.connWG.Wait()

	assertLoginRefused(t, conn, "You are permanently banned on this server.")
	// The offending IP should have been added to the ban list.
	assert.Equal(t, []string{"1.2.3.4"}, ban.added)
	// A banned user never becomes a live connection.
	assert.Empty(t, srv.ClientMgr.List())
}

func TestUsernameBanCoversMixedCaseLogin(t *testing.T) {
	srv := newLoginTestServer(nil)
	srv.AccountManager = emptyAccountManager(t.TempDir())
	require.NoError(t, srv.AccountManager.Create(*accountWithPassword(t, "Bob", "password")))
	for _, banned := range []string{"Bob", "BOB"} {
		srv.BanList = newTempBanFile(t)
		require.NoError(t, srv.BanList.BanUsername(banned))
		conn := &scriptedConn{in: loginInput(t, "BOB", "password")}
		require.NoError(t, srv.handleNewConnection(t.Context(), conn, "1.2.3.4:9999"))
		srv.connWG.Wait()
		assertLoginRefused(t, conn, "You are permanently banned on this server.")
	}
}

func TestUsernameBanSurvivesCaseOnlyRename(t *testing.T) {
	srv := newLoginTestServer(nil)
	srv.AccountManager = emptyAccountManager(t.TempDir())
	srv.BanList = newTempBanFile(t)
	account := accountWithPassword(t, "bob", "password")
	require.NoError(t, srv.AccountManager.Create(*account))
	require.NoError(t, srv.BanList.BanUsername("bob"))
	require.NoError(t, srv.AccountManager.Update(*account, "Bob"))

	conn := &scriptedConn{in: loginInput(t, "Bob", "password")}
	require.NoError(t, srv.handleNewConnection(t.Context(), conn, "1.2.3.4:9999"))
	srv.connWG.Wait()
	assertLoginRefused(t, conn, ErrMsgPermanentBan)
}

func TestServer_handleNewConnection_bannedIP(t *testing.T) {
	srv := newLoginTestServer(map[string]*Account{
		"admin": accountWithPassword(t, "admin", "password"),
	})
	until := time.Now().Add(time.Hour)
	for want, ban := range map[string]*stubBanMgr{
		"You are permanently banned on this server.": {ipBanned: true},
		"You are temporarily banned on this server.": {ipBanned: true, banUntil: &until},
	} {
		srv.BanList = ban
		// The ban is what a banned user hears of, even with a wrong password.
		for _, password := range []string{"password", "wrong"} {
			conn := &scriptedConn{in: loginInput(t, "admin", password)}

			require.NoError(t, srv.handleNewConnection(context.Background(), conn, "5.6.7.8:1111"))
			srv.connWG.Wait()

			assertLoginRefused(t, conn, want)
			assert.Empty(t, srv.ClientMgr.List())
		}
	}
}

// What a client sent behind the request that got it disconnected is not acted on: the session is
// gone, and others would be told of a user who has left.
func TestServer_handleNewConnection_requestBehindADisconnect(t *testing.T) {
	account := accountWithPassword(t, "guest", "", hotline.AccessAnyName)
	srv := newLoginTestServer(map[string]*Account{"guest": account})
	srv.BanList = &stubBanMgr{bannedNicknames: map[string]bool{"Banned": true}}

	handled := false
	srv.handlers = map[hotline.TranType]HandlerFunc{
		hotline.TranSetClientUserInfo: HandleSetClientUserInfo,
		hotline.TranKeepAlive: func(*ClientConn, *Transaction) []Transaction {
			handled = true
			return nil
		},
	}
	conn := &scriptedConn{in: loginInput(t, "guest", "",
		hotline.NewField(hotline.FieldUserName, []byte("Fine")),
		hotline.NewField(hotline.FieldUserIconID, []byte{0, 128}),
	)}
	conn.in.Write(serializeTransaction(t, NewTransaction(hotline.TranSetClientUserInfo, hotline.ClientID(0),
		hotline.NewField(hotline.FieldUserName, []byte("Banned")))))
	conn.in.Write(serializeTransaction(t, NewTransaction(hotline.TranKeepAlive, hotline.ClientID(0))))

	require.NoError(t, srv.handleNewConnection(context.Background(), conn, "192.0.2.1:1234"))
	srv.connWG.Wait()

	assert.Empty(t, srv.ClientMgr.List())
	assert.False(t, handled, "the request behind the one that ended the session")
}

// assertLoginRefused checks that the server's whole answer to the login of loginInput is an error
// reply with the given text, as in the original servers.
func assertLoginRefused(t *testing.T, conn *scriptedConn, text string) {
	t.Helper()
	want := serializeTransaction(t, Transaction{
		IsReply: true, ID: loginInputID, ErrorCode: 1,
		Fields: []hotline.Field{hotline.NewField(hotline.FieldError, []byte(text))},
	})
	assert.Equal(t, string(hotline.ServerHandshake)+string(want), string(conn.written()))
}

// A refused client is left to hang up, or it might not get to read why it was refused. What it
// sends in the meantime is ignored, and it cannot stay for ever.
func TestServer_handleNewConnection_refusedClientHangsUp(t *testing.T) {
	serve := func(t *testing.T, timeout time.Duration) (net.Conn, chan error) {
		srv := newLoginTestServer(nil)
		srv.BanList = &stubBanMgr{ipBanned: true}
		srv.loginTimeout = timeout
		client, server := net.Pipe()
		t.Cleanup(func() { _ = client.Close() })
		done := make(chan error, 1)
		go func() {
			done <- srv.handleNewConnection(context.Background(), server, "5.6.7.8:1111")
			_ = server.Close()
		}()
		require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))
		go func() { _, _ = client.Write(loginInput(t, "guest", "").Bytes()) }()
		_, err := io.ReadFull(client, make([]byte, len(hotline.ServerHandshake)))
		require.NoError(t, err)
		reply := make([]byte, 512)
		n, err := client.Read(reply)
		require.NoError(t, err)
		require.Contains(t, string(reply[:n]), ErrMsgPermanentBan)
		return client, done
	}

	t.Run("the client hangs up", func(t *testing.T) {
		client, done := serve(t, time.Minute)
		_, err := client.Write(serializeTransaction(t, NewTransaction(hotline.TranKeepAlive, 0)))
		require.NoError(t, err, "the connection was closed on the client")
		select {
		case err := <-done:
			t.Fatalf("the server did not wait for the client to hang up: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		require.NoError(t, client.Close())
		require.NoError(t, <-done)
	})

	t.Run("the client stays", func(t *testing.T) {
		client, done := serve(t, 100*time.Millisecond)
		_, err := client.Read(make([]byte, 1))
		assert.ErrorIs(t, err, io.EOF)
		require.NoError(t, <-done)
	})
}

func TestServer_handleNewConnection_bannedAgreementFallback(t *testing.T) {
	account := accountWithPassword(t, "guest", "")
	account.Name = "Banned"
	srv := newLoginTestServer(map[string]*Account{"guest": account})
	srv.handlers = map[hotline.TranType]HandlerFunc{hotline.TranAgreed: HandleTranAgreed}
	ban := &stubBanMgr{bannedNicknames: map[string]bool{"Banned": true}}
	srv.BanList = ban
	presence := &stubPresence{}
	srv.Presence = presence

	conn := &scriptedConn{in: loginInput(t, "guest", "")}
	conn.in.Write(serializeTransaction(t, NewTransaction(hotline.TranAgreed, 0)))
	require.NoError(t, srv.handleNewConnection(t.Context(), conn, "192.0.2.1:1234"))
	srv.connWG.Wait()

	assert.Equal(t, []string{"192.0.2.1"}, ban.added)
	assert.Contains(t, string(conn.written()), ErrMsgPermanentBan)
	assert.Empty(t, presence.renamed)
	assert.Equal(t, []string{"guest:Banned"}, presence.disconnected)
}

func TestServer_handleNewConnection_legacyNicknameBan(t *testing.T) {
	for _, tc := range []struct {
		name         string
		suppliedName string
		accountName  string
		anyName      bool
		banErr       error
		wantBanned   bool
	}{
		{
			name: "banned client nickname", suppliedName: "Banned", accountName: "Allowed",
			anyName: true, wantBanned: true,
		},
		{
			name: "banned enforced account name", suppliedName: "Allowed", accountName: "Banned",
			wantBanned: true,
		},
		{
			name: "banned client nickname overridden by account", suppliedName: "Banned", accountName: "Allowed",
		},
		{
			name: "allowed client nickname", suppliedName: "Allowed", accountName: "Banned",
			anyName: true,
		},
		{
			name: "IP ban persistence failure still rejects login", suppliedName: "Banned", accountName: "Allowed",
			anyName: true, banErr: errors.New("cannot save ban"), wantBanned: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := accountWithPassword(t, "guest", "")
			account.Name = tc.accountName
			if tc.anyName {
				account.Access.Set(hotline.AccessAnyName)
			}
			srv := newLoginTestServer(map[string]*Account{"guest": account})
			ban := &stubBanMgr{bannedNicknames: map[string]bool{"Banned": true}, addErr: tc.banErr}
			srv.BanList = ban
			presence := &stubPresence{}
			srv.Presence = presence

			handled := false
			srv.handlers = map[hotline.TranType]HandlerFunc{
				hotline.TranKeepAlive: func(*ClientConn, *Transaction) []Transaction {
					handled = true
					return nil
				},
			}
			conn := &scriptedConn{in: loginInput(t, "guest", "",
				hotline.NewField(hotline.FieldUserName, []byte(tc.suppliedName)),
				hotline.NewField(hotline.FieldUserIconID, []byte{0, 128}),
			)}
			conn.in.Write(serializeTransaction(t, NewTransaction(hotline.TranKeepAlive, hotline.ClientID(0))))

			err := srv.handleNewConnection(context.Background(), conn, "192.0.2.1:1234")
			srv.connWG.Wait()
			require.NoError(t, err)
			assert.Empty(t, srv.ClientMgr.List())

			out := string(conn.written())
			if tc.wantBanned {
				assert.False(t, handled, "banned users must not reach the transaction loop")
				assertLoginRefused(t, conn, "You are permanently banned on this server.")
				assert.Empty(t, presence.connected)
				assert.Equal(t, []string{"192.0.2.1"}, ban.added)
				assert.Empty(t, presence.renamed, "do not announce the banned nickname")
				assert.Zero(t, srv.Stats.Get(StatConnectionCounter))
			} else {
				assert.True(t, handled)
				assert.Contains(t, out, "Test Server")
				assert.Empty(t, ban.added)
				assert.Equal(t, []string{"guest:Allowed"}, presence.renamed)
			}
		})
	}
}

func TestServer_handleNewConnection_handshakeFailure(t *testing.T) {
	srv := newLoginTestServer(nil)

	// Wrong protocol bytes: handshake must fail before any login processing.
	conn := &scriptedConn{in: bytes.NewBuffer([]byte("XXXXYYYY\x00\x01\x00\x02"))}

	err := srv.handleNewConnection(context.Background(), conn, "9.9.9.9:2222")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "handshake")
}

// stubPresence records PresenceTracker callbacks for assertion.
type stubPresence struct {
	connected    []string
	renamed      []string
	disconnected []string
}

func (s *stubPresence) UserConnected(login, ip string) {
	s.connected = append(s.connected, login)
}
func (s *stubPresence) UserRenamed(login, oldNickname, newNickname, ip string) {
	s.renamed = append(s.renamed, login+":"+newNickname)
}
func (s *stubPresence) UserDisconnected(login, nickname, ip string) {
	s.disconnected = append(s.disconnected, login+":"+nickname)
}

// stubBanMgr is a minimal BanMgr for exercising the ban branches of handleNewConnection.
type stubBanMgr struct {
	usernameBanned  bool
	ipBanned        bool
	bannedNicknames map[string]bool
	banUntil        *time.Time
	added           []string
	addErr          error
}

func (s *stubBanMgr) Add(ip string, until *time.Time) error {
	s.added = append(s.added, ip)
	return s.addErr
}
func (s *stubBanMgr) IsBanned(ip string) (bool, *time.Time)  { return s.ipBanned, s.banUntil }
func (s *stubBanMgr) UnbanIP(ip string) error                { return nil }
func (s *stubBanMgr) BanUsername(username string) error      { return nil }
func (s *stubBanMgr) UnbanUsername(username string) error    { return nil }
func (s *stubBanMgr) IsUsernameBanned(username string) bool  { return s.usernameBanned }
func (s *stubBanMgr) BanNickname(nickname string) error      { return nil }
func (s *stubBanMgr) UnbanNickname(nickname string) error    { return nil }
func (s *stubBanMgr) IsNicknameBanned(nickname string) bool  { return s.bannedNicknames[nickname] }
func (s *stubBanMgr) ListBannedIPs() ([]string, error)       { return nil, nil }
func (s *stubBanMgr) ListBannedUsernames() ([]string, error) { return nil, nil }
func (s *stubBanMgr) ListBannedNicknames() ([]string, error) { return nil, nil }
