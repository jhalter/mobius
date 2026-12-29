package mobius

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingListener returns a temporary accept error a fixed number of times, then reports that
// it is closed.
type failingListener struct {
	failures int
	calls    int
}

func (l *failingListener) Accept() (net.Conn, error) {
	l.calls++
	if l.calls <= l.failures {
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EMFILE)}
	}
	return nil, net.ErrClosed
}

func (l *failingListener) Close() error   { return nil }
func (l *failingListener) Addr() net.Addr { return &net.TCPAddr{} }

// Running out of file descriptors made the transfer listener return, which stopped the whole
// server, and made the session listener spin. Both must back off and keep accepting.
func TestAcceptLoopsSurviveTemporaryErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(*Server, context.Context, net.Listener) error
	}{
		{"session port", (*Server).Serve},
		{"file transfer port", (*Server).ServeFileTransfers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{Logger: NewTestLogger()}
			ln := &failingListener{failures: 3}

			start := time.Now()
			err := tc.serve(s, context.Background(), ln)

			assert.ErrorIs(t, err, net.ErrClosed, "only closing the listener may end the loop")
			assert.Equal(t, 4, ln.calls)
			assert.GreaterOrEqual(t, time.Since(start), 5*time.Millisecond+10*time.Millisecond+20*time.Millisecond)
		})
	}
}

func TestWaitAfterAcceptError(t *testing.T) {
	var delay time.Duration
	for _, want := range []time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond} {
		assert.True(t, waitAfterAcceptError(context.Background(), &delay))
		assert.Equal(t, want, delay)
	}

	// The delay is capped, and a cancelled context ends the wait at once.
	delay = 800 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	assert.False(t, waitAfterAcceptError(ctx, &delay))
	assert.Equal(t, maxAcceptBackoff, delay)
	assert.Less(t, time.Since(start), 100*time.Millisecond)
}

func TestTransferPortClosesIdleConnections(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &Server{
		Logger:                NewTestLogger(),
		FileTransferMgr:       NewMemFileTransferMgr(),
		transferHeaderTimeout: 100 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.ServeFileTransfers(ctx, ln) }()
	defer func() { _ = ln.Close() }()

	conn, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

	start := time.Now()
	_, err = conn.Read(make([]byte, 1))
	assert.Error(t, err, "the server must close a connection that never sends a header")
	assert.Less(t, time.Since(start), 2*time.Second)
}

// deadlineRecorder records the order of read deadline changes and reads.
type deadlineRecorder struct {
	mu     sync.Mutex
	in     *bytes.Buffer
	events []string
}

func (r *deadlineRecorder) record(e string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, e)
}

func (r *deadlineRecorder) Read(p []byte) (int, error) {
	r.record("read")
	return r.in.Read(p)
}

func (r *deadlineRecorder) Write(p []byte) (int, error) { return len(p), nil }

func (r *deadlineRecorder) SetReadDeadline(t time.Time) error {
	if t.IsZero() {
		r.record("clear")
	} else {
		r.record("set")
	}
	return nil
}

// The header deadline must not limit the transfer that follows it.
func TestTransferHeaderDeadlineIsClearedAfterHeader(t *testing.T) {
	header := append(append([]byte{}, hotline.HTXF[:]...), make([]byte, 12)...)
	rec := &deadlineRecorder{in: bytes.NewBuffer(header)}
	s := &Server{Logger: NewTestLogger(), FileTransferMgr: NewMemFileTransferMgr()}

	err := s.handleFileTransfer(context.Background(), rec)
	assert.ErrorIs(t, err, errFileTransferReference)

	require.NotEmpty(t, rec.events)
	assert.Equal(t, "set", rec.events[0], "the deadline is set before the header is read")
	assert.Equal(t, "clear", rec.events[len(rec.events)-1], "and cleared once it has been read")
	assert.NotContains(t, rec.events[1:len(rec.events)-1], "set")
}

func startTransferPipe(t *testing.T, s *Server, ft *FileTransfer) (net.Conn, <-chan error) {
	t.Helper()
	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	done := make(chan error, 1)
	go func() {
		defer func() { _ = server.Close() }()
		done <- s.handleFileTransfer(t.Context(), server)
	}()
	_, err := client.Write(transferHeader(t, ft.RefNum))
	require.NoError(t, err)
	return client, done
}

func TestIdleFolderUploadReleasesPath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		folder := filepath.Join(root, "Uploads")
		require.NoError(t, os.Mkdir(folder, 0755))
		s, err := NewServer(WithConfig(Config{FileRoot: root}), WithLogger(NewTestLogger()))
		require.NoError(t, err)
		guest := newQueueTestClient(s)
		ft := guest.NewFolderUploadTransfer(root, []byte("Uploads"), nil, nil, 1)
		client, done := startTransferPipe(t, s, ft)

		// The guest resumes an existing folder but never sends the first item.
		action := make([]byte, 2)
		_, err = io.ReadFull(client, action)
		require.NoError(t, err)
		require.Equal(t, hotline.FolderActionNextFile.Bytes(), action)
		require.True(t, s.uploads.activeIn(root))

		select {
		case err := <-done:
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		case <-time.After(61 * time.Second):
			t.Fatal("idle folder upload did not time out")
		}
		assert.Same(t, guest, s.ClientMgr.Get(guest.ID))
		assert.False(t, s.uploads.activeIn(root))
		end, ok := s.uploads.begin(filepath.Join(folder, "other.txt"))
		require.True(t, ok)
		end()
	})
}

func TestUploadReadDeadlineRenewsOnProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		s, err := NewServer(WithConfig(Config{FileRoot: root}), WithLogger(NewTestLogger()))
		require.NoError(t, err)
		ft := newQueueTestClient(s).NewFileTransfer(FileUpload, root, []byte("slow.txt"), nil, nil)
		client, done := startTransferPipe(t, s, ft)

		// The upload takes two minutes but no read waits a minute.
		data := []byte("abc")
		payload := buildUploadFFO("slow.txt", data)
		_, err = client.Write(payload[:len(payload)-len(data)])
		require.NoError(t, err)
		for _, b := range data {
			time.Sleep(40 * time.Second)
			_, err = client.Write([]byte{b})
			require.NoError(t, err)
		}
		require.NoError(t, client.Close())
		require.NoError(t, <-done)
		got, err := os.ReadFile(filepath.Join(root, "slow.txt"))
		require.NoError(t, err)
		assert.Equal(t, "abc", string(got))
	})
}

// receiveFolderDownloadFile asks for the item whose header the server has sent and reads the
// file, leaving the server waiting to hear what the client wants next.
func receiveFolderDownloadFile(t *testing.T, client net.Conn) {
	t.Helper()
	_, err := client.Write(hotline.FolderActionSendFile.Bytes())
	require.NoError(t, err)
	var transferSize [4]byte
	_, err = io.ReadFull(client, transferSize[:])
	require.NoError(t, err)
	var ffo hotline.FlattenedFileObject
	_, err = ffo.ReadFrom(client)
	require.NoError(t, err)
	_, err = io.CopyN(io.Discard, client, int64(ffo.DataHeader.DataSize))
	require.NoError(t, err)
	if ffo.ForkCount == 3 {
		var header [16]byte
		_, err = io.ReadFull(client, header[:])
		require.NoError(t, err)
		var rsrc hotline.ForkHeader
		require.NoError(t, rsrc.UnmarshalBinary(header[:]))
		_, err = io.CopyN(io.Discard, client, int64(rsrc.DataSize))
		require.NoError(t, err)
	}
}

// A write returns when the system has taken the data, so the server begins to wait for a slow
// client's next request while the client is still receiving the file. The wait allows for that.
func TestFolderDownloadWaitsForAFileToBeReceived(t *testing.T) {
	startDownload := func(t *testing.T, size int) (net.Conn, <-chan error) {
		root := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(root, "Folder"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "Folder", "a.bin"), make([]byte, size), 0644))
		require.NoError(t, os.WriteFile(filepath.Join(root, "Folder", "b.bin"), nil, 0644))
		s, err := NewServer(WithConfig(Config{FileRoot: root}), WithLogger(NewTestLogger()))
		require.NoError(t, err)
		ft := newQueueTestClient(s).NewFileTransfer(FolderDownload, root, []byte("Folder"), nil, nil)
		client, done := startTransferPipe(t, s, ft)
		_, err = client.Write(hotline.FolderActionSendFile.Bytes())
		require.NoError(t, err)
		name, _ := readFolderDownloadHeader(t, client)
		require.Equal(t, "a.bin", name)
		receiveFolderDownloadFile(t, client)
		return client, done
	}

	t.Run("after a large file", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// 300 KB take five minutes at the slowest rate allowed for.
			client, done := startDownload(t, 300<<10)
			time.Sleep(5 * time.Minute)
			select {
			case err := <-done:
				t.Fatalf("the download ended while its file may still be on its way: %v", err)
			default:
			}

			_, err := client.Write(hotline.FolderActionNextFile.Bytes())
			require.NoError(t, err)
			name, _ := readFolderDownloadHeader(t, client)
			require.Equal(t, "b.bin", name)
			_, err = client.Write(hotline.FolderActionNextFile.Bytes())
			require.NoError(t, err)
			require.NoError(t, <-done)
		})
	})

	t.Run("after a small file", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, done := startDownload(t, 100)
			select {
			case err := <-done:
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			case <-time.After(61 * time.Second):
				t.Fatal("a silent folder download did not time out")
			}
		})
	})
}

func TestLoginTimeout(t *testing.T) {
	accounts := map[string]*Account{"guest": accountWithPassword(t, "guest", "")}

	serve := func(t *testing.T) (*net.TCPConn, <-chan error) {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })

		s := newLoginTestServer(accounts)
		s.loginTimeout = 100 * time.Millisecond

		done := make(chan error, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				done <- err
				return
			}
			defer func() { _ = conn.Close() }()
			done <- s.handleNewConnection(context.Background(), conn, conn.RemoteAddr().String())
		}()

		client, err := net.Dial("tcp", ln.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		return client.(*net.TCPConn), done
	}

	for _, tc := range []struct {
		name string
		send []byte
	}{
		{"nothing sent", nil},
		{"handshake only", []byte(hotline.ClientHandshake)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, done := serve(t)
			if tc.send != nil {
				_, err := client.Write(tc.send)
				require.NoError(t, err)
			}
			select {
			case err := <-done:
				assert.ErrorIs(t, err, os.ErrDeadlineExceeded)
			case <-time.After(2 * time.Second):
				t.Fatal("an unauthenticated connection was not closed")
			}
		})
	}

	t.Run("logged in sessions are not timed", func(t *testing.T) {
		client, done := serve(t)
		_, err := client.Write(loginInput(t, "guest", "", hotline.NewField(hotline.FieldUserName, []byte("idle"))).Bytes())
		require.NoError(t, err)

		select {
		case err := <-done:
			t.Fatalf("an idle logged-in session was closed: %v", err)
		case <-time.After(500 * time.Millisecond):
		}

		require.NoError(t, client.Close())
		select {
		case err := <-done:
			// The session ends with whatever the closed connection reports: a reset or EOF,
			// depending on the platform.
			t.Logf("session ended: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("session did not end after the client closed")
		}
	})
}

// IDs are 16 bits. When the counter wraps, a new client must not take a connected client's ID.
func TestMemClientMgr_AddSkipsIDsInUse(t *testing.T) {
	mgr := NewMemClientMgr()
	first := &ClientConn{}
	mgr.Add(first)
	require.Equal(t, hotline.ClientID(1), first.ID)

	mgr.nextClientID.Store(0xFFFE)
	last := &ClientConn{}
	mgr.Add(last)
	assert.Equal(t, hotline.ClientID(65535), last.ID)

	wrapped := &ClientConn{}
	mgr.Add(wrapped)
	assert.Equal(t, hotline.ClientID(2), wrapped.ID, "skip 0 and the ID still held by the first client")

	assert.Same(t, first, mgr.Get(first.ID))
	assert.Same(t, last, mgr.Get(last.ID))
	assert.Same(t, wrapped, mgr.Get(wrapped.ID))
	assert.Len(t, mgr.List(), 3)

	// A freed ID can be reused once the counter reaches it again.
	mgr.Delete(first.ID)
	mgr.nextClientID.Store(0)
	reused := &ClientConn{}
	mgr.Add(reused)
	assert.Equal(t, hotline.ClientID(1), reused.ID)
}

// A connection from an address that already has MaxConnectionsPerIP of them is closed after the
// handshake without a word, as in the original server. IPv4 addresses seen through an IPv6 socket count as the same address.
func TestServer_handleNewConnection_maxConnectionsPerIP(t *testing.T) {
	srv := newLoginTestServer(map[string]*Account{
		"admin": accountWithPassword(t, "admin", "password"),
	})
	srv.Config.MaxConnectionsPerIP = 2
	full, _ := sessionAddr("1.2.3.4:1")
	require.True(t, srv.acquireIPSession(full))
	require.True(t, srv.acquireIPSession(full))

	for _, remote := range []string{"1.2.3.4:5000", "[::ffff:1.2.3.4]:5001"} {
		conn := &scriptedConn{in: loginInput(t, "admin", "password")}
		require.NoError(t, srv.handleNewConnection(context.Background(), conn, remote))
		srv.connWG.Wait()

		assert.Equal(t, string(hotline.ServerHandshake), string(conn.written()), remote)
		assert.Empty(t, srv.ClientMgr.List())
	}
	assert.Equal(t, 2, srv.ipSessions[full], "refused connections are not counted")

	// Another address is unaffected, and a session gives its place back when it ends.
	other := &scriptedConn{in: loginInput(t, "admin", "password")}
	require.NoError(t, srv.handleNewConnection(context.Background(), other, "5.6.7.8:1000"))
	srv.connWG.Wait()
	assert.Contains(t, string(other.written()), "Test Server")
	assert.NotContains(t, srv.ipSessions, netip.MustParseAddr("5.6.7.8"))

	srv.releaseIPSession(full)
	again := &scriptedConn{in: loginInput(t, "admin", "password")}
	require.NoError(t, srv.handleNewConnection(context.Background(), again, "1.2.3.4:5002"))
	srv.connWG.Wait()
	assert.Contains(t, string(again.written()), "Test Server", "a freed place can be used")
	assert.Equal(t, 1, srv.ipSessions[full])
}

func TestServer_acquireIPSession_unlimited(t *testing.T) {
	srv := &Server{}
	addr := netip.MustParseAddr("10.0.0.1")
	for range 100 {
		require.True(t, srv.acquireIPSession(addr))
	}
	for range 100 {
		srv.releaseIPSession(addr)
	}
	assert.Empty(t, srv.ipSessions)
}

func TestSessionAddr(t *testing.T) {
	for remote, want := range map[string]string{
		"1.2.3.4:5":          "1.2.3.4",
		"[::ffff:1.2.3.4]:5": "1.2.3.4",
		"[fe80::1%en0]:5":    "fe80::1",
		"[2001:db8::1]:5":    "2001:db8::1",
	} {
		got, ok := sessionAddr(remote)
		require.True(t, ok, remote)
		assert.Equal(t, want, got.String(), remote)
	}
	_, ok := sessionAddr("pipe")
	assert.False(t, ok, "addresses that are not IP:port are not limited")
}
