package mobius

import (
	"bytes"
	"context"
	"encoding/binary"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jhalter/go-hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newQueueTestServer(maxTotal, maxPerClient int) *Server {
	srv := &Server{
		FileTransferMgr: NewMemFileTransferMgr(),
		ClientMgr:       NewMemClientMgr(),
		Stats:           NewStats(),
		Logger:          NewTestLogger(),
	}
	srv.Downloads = NewDownloadQueue(maxTotal, maxPerClient, srv.Stats)
	return srv
}

func newQueueTestClient(srv *Server) *ClientConn {
	cc := &ClientConn{Server: srv, Account: &Account{Login: "guest"}, ClientFileTransferMgr: NewClientFileTransferMgr()}
	srv.ClientMgr.Add(cc)
	return cc
}

// requestDownload registers and queues a download the way the request handler does, without
// announcing it, and returns the waiting count for its reply.
func requestDownloadTransfer(t *testing.T, cc *ClientConn, name string) (*FileTransfer, int) {
	t.Helper()
	ft := cc.NewFileTransfer(hotline.FileDownload, "/root", []byte(name), nil, []byte{0, 0, 0, 1})
	position, err := cc.QueueDownload(ft)
	require.NoError(t, err)
	return ft, position
}

// queueDownload is requestDownload followed by sending the reply, after which the client may be
// told of position changes.
func queueDownload(t *testing.T, cc *ClientConn, name string) (*FileTransfer, int) {
	t.Helper()
	ft, position := requestDownloadTransfer(t, cc, name)
	cc.Server.Downloads.Announce(cc)
	return ft, position
}

// sentPositions drains cc's send queue and returns the queue positions it was sent in Download
// Info transactions, by reference number, in the order they were sent.
func sentPositions(t *testing.T, cc *ClientConn) map[FileTransferID][]int {
	t.Helper()
	cc.initSendQueue()
	got := map[FileTransferID][]int{}
	for {
		select {
		case tran := <-cc.sendCh:
			require.Equal(t, hotline.TranDownloadInfo, tran.Type)
			assert.Equal(t, cc.ID, tran.ClientID)
			ref := FileTransferID(tran.Field(hotline.FieldRefNum).Data)
			got[ref] = append(got[ref], int(binary.BigEndian.Uint16(tran.Field(hotline.FieldWaitingCount).Data)))
		default:
			return got
		}
	}
}

func isReady(ft *FileTransfer) bool {
	select {
	case <-ft.queue.ready:
		return true
	default:
		return false
	}
}

func TestDownloadQueue_GlobalLimit(t *testing.T) {
	srv := newQueueTestServer(2, 0)
	a, b, c := newQueueTestClient(srv), newQueueTestClient(srv), newQueueTestClient(srv)

	a1, pa1 := queueDownload(t, a, "a1")
	_, pb1 := queueDownload(t, b, "b1")
	c1, pc1 := queueDownload(t, c, "c1")
	c2, pc2 := queueDownload(t, c, "c2")

	assert.Equal(t, []int{0, 0, 1, 2}, []int{pa1, pb1, pc1, pc2})
	assert.Equal(t, hotline.Field{Type: hotline.FieldWaitingCount, Data: []byte{0, 1}}, NewWaitingCountField(pc1))
	assert.True(t, isReady(a1))
	assert.False(t, isReady(c1))
	assert.Equal(t, 2, srv.Stats.Get(StatWaitingDownloads))
	assert.Empty(t, sentPositions(t, c), "a new download's position goes in its reply, not in Download Info")

	srv.Downloads.Release(a1)

	assert.True(t, isReady(c1))
	assert.Equal(t, map[FileTransferID][]int{c1.RefNum: {0}, c2.RefNum: {1}}, sentPositions(t, c))
	assert.Equal(t, 1, srv.Stats.Get(StatWaitingDownloads))
	assert.NoError(t, srv.Downloads.Wait(context.Background(), c1))
}

// A download held back only by its own client's limit does not hold up other clients.
func TestDownloadQueue_PerClientLimitSkips(t *testing.T) {
	srv := newQueueTestServer(2, 1)
	a, b, c := newQueueTestClient(srv), newQueueTestClient(srv), newQueueTestClient(srv)

	a1, pa1 := queueDownload(t, a, "a1")
	a2, pa2 := queueDownload(t, a, "a2")
	b1, pb1 := queueDownload(t, b, "b1")
	c1, pc1 := queueDownload(t, c, "c1")
	assert.Equal(t, []int{0, 1, 0, 2}, []int{pa1, pa2, pb1, pc1})

	srv.Downloads.Release(b1)

	assert.True(t, isReady(c1), "c1 passes a2, which is held back by a's own limit")
	assert.False(t, isReady(a2))
	assert.Equal(t, map[FileTransferID][]int{c1.RefNum: {0}}, sentPositions(t, c))
	assert.Empty(t, sentPositions(t, a), "a2 is still first in line, so it is not told again")

	srv.Downloads.Release(a1)
	assert.True(t, isReady(a2))
	assert.Equal(t, map[FileTransferID][]int{a2.RefNum: {0}}, sentPositions(t, a))
}

func TestDownloadQueue_UnlimitedAndExempt(t *testing.T) {
	srv := newQueueTestServer(0, 0)
	cc := newQueueTestClient(srv)
	for range 20 {
		ft, position := queueDownload(t, cc, "f")
		assert.Zero(t, position)
		assert.True(t, isReady(ft))
	}

	limited := newQueueTestServer(1, 1)
	lc := newQueueTestClient(limited)
	queueDownload(t, lc, "takes the only slot")
	preview := lc.NewFileTransfer(hotline.FileDownload, "/root", []byte("p"), nil, nil, func(ft *FileTransfer) { ft.Options = []byte{0, 2} })
	banner := lc.NewFileTransfer(hotline.BannerDownload, "", nil, nil, nil)
	upload := lc.NewFileTransfer(hotline.FileUpload, "/root", []byte("u"), nil, nil)
	for _, ft := range []*FileTransfer{preview, banner, upload} {
		position, err := lc.QueueDownload(ft)
		require.NoError(t, err)
		assert.Zero(t, position)
		assert.Nil(t, ft.queue, "type %d is not queued", ft.Type)
		assert.NoError(t, limited.Downloads.Wait(context.Background(), ft))
	}
	folder := lc.NewFileTransfer(hotline.FolderDownload, "/root", []byte("d"), nil, nil)
	position, err := lc.QueueDownload(folder)
	require.NoError(t, err)
	assert.Equal(t, 1, position, "folder downloads are queued")

	// A download that is never queued is not limited.
	unqueued := lc.NewFileTransfer(hotline.FileDownload, "/root", []byte("direct"), nil, nil)
	assert.NoError(t, limited.Downloads.Wait(context.Background(), unqueued))

	// Without a queue, as in Servers built by hand, nothing is limited.
	plain := &ClientConn{Server: &Server{FileTransferMgr: NewMemFileTransferMgr()}, ClientFileTransferMgr: NewClientFileTransferMgr()}
	ft := plain.NewFileTransfer(hotline.FileDownload, "/root", []byte("f"), nil, nil)
	position, err = plain.QueueDownload(ft)
	assert.NoError(t, err)
	assert.Zero(t, position)
	assert.Nil(t, ft.queue)
}

func TestDownloadQueue_ReleaseIsIdempotent(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	a, b, c := newQueueTestClient(srv), newQueueTestClient(srv), newQueueTestClient(srv)
	a1, _ := queueDownload(t, a, "a1")
	b1, _ := queueDownload(t, b, "b1")
	c1, _ := queueDownload(t, c, "c1")

	srv.Downloads.Release(a1)
	srv.Downloads.Release(a1)

	assert.True(t, isReady(b1))
	assert.False(t, isReady(c1), "releasing twice frees one slot")

	// Releasing a transfer that was never queued does nothing.
	srv.Downloads.Release(a.NewFileTransfer(hotline.BannerDownload, "", nil, nil, nil))
	assert.False(t, isReady(c1))
}

func TestDownloadQueue_CancelClient(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	a, b, c := newQueueTestClient(srv), newQueueTestClient(srv), newQueueTestClient(srv)
	a1, _ := queueDownload(t, a, "a1")
	b1, _ := queueDownload(t, b, "b1")
	queueDownload(t, b, "b2")
	c1, pc1 := queueDownload(t, c, "c1")
	require.Equal(t, 3, pc1)

	waitErr := make(chan error, 1)
	go func() { waitErr <- srv.Downloads.Wait(context.Background(), b1) }()

	srv.Downloads.CancelClient(b)

	assert.ErrorIs(t, <-waitErr, ErrTransferOwnerGone)
	assert.Equal(t, map[FileTransferID][]int{c1.RefNum: {1}}, sentPositions(t, c))
	assert.Equal(t, 1, srv.Stats.Get(StatWaitingDownloads))
	assert.True(t, isReady(a1), "downloads holding a slot are not cancelled")
	assert.NotPanics(t, func() { srv.Downloads.Release(b1) }, "releasing a cancelled download is safe")
}

func TestDownloadQueue_WaitEndsWithContext(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	cc := newQueueTestClient(srv)
	queueDownload(t, cc, "a")
	queued, _ := queueDownload(t, cc, "b")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, srv.Downloads.Wait(ctx, queued), context.DeadlineExceeded)
}

// A position change before the reply has been sent is held back, because the client cannot yet
// know the reference number. Once the reply is out, the client is told where the download stands.
func TestDownloadQueue_NoDownloadInfoBeforeReply(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	a, b, c := newQueueTestClient(srv), newQueueTestClient(srv), newQueueTestClient(srv)
	a1, _ := queueDownload(t, a, "a1")

	b1, pb1 := requestDownloadTransfer(t, b, "b1")
	c1, pc1 := requestDownloadTransfer(t, c, "c1")
	require.Equal(t, []int{1, 2}, []int{pb1, pc1})

	srv.Downloads.Release(a1) // b1 starts and c1 moves up before either reply is sent

	assert.True(t, isReady(b1))
	assert.Empty(t, sentPositions(t, b), "nothing may precede the reply")
	assert.Empty(t, sentPositions(t, c))

	srv.Downloads.Announce(b)
	srv.Downloads.Announce(c)
	assert.Equal(t, map[FileTransferID][]int{b1.RefNum: {0}}, sentPositions(t, b))
	assert.Equal(t, map[FileTransferID][]int{c1.RefNum: {1}}, sentPositions(t, c))

	srv.Downloads.Announce(c)
	assert.Empty(t, sentPositions(t, c), "a download is announced once")
}

// Concurrent changes reach each client in the order they happened, so the last position a
// client hears is the one its download really has.
func TestDownloadQueue_LastDownloadInfoIsCurrent(t *testing.T) {
	srv := newQueueTestServer(2, 0)
	watcher := newQueueTestClient(srv)
	var held []*FileTransfer
	for range 4 {
		ft, _ := queueDownload(t, newQueueTestClient(srv), "h")
		held = append(held, ft)
	}
	watched, _ := queueDownload(t, watcher, "w")

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i < len(held) {
				srv.Downloads.Release(held[i])
				return
			}
			cc := newQueueTestClient(srv)
			for range 20 {
				ft := cc.NewFileTransfer(hotline.FileDownload, "/root", []byte("churn"), nil, nil)
				if _, err := cc.QueueDownload(ft); err != nil {
					continue
				}
				srv.Downloads.Announce(cc)
				if rand.IntN(2) == 0 {
					srv.Downloads.Release(ft)
				}
			}
			srv.Downloads.CancelClient(cc)
		}()
	}
	wg.Wait()

	sent := sentPositions(t, watcher)[watched.RefNum]
	require.NotEmpty(t, sent)
	want := 0
	if !isReady(watched) {
		for i, ft := range srv.Downloads.Waiting(watcher) {
			if ft == watched {
				want = i + 1
			}
		}
	}
	assert.Equal(t, want, sent[len(sent)-1])
}

// A session that ended while its request was being handled does not keep a slot: nothing would
// ever release it.
func TestDownloadQueue_OwnerGoneBeforeQueueing(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	cc := newQueueTestClient(srv)
	ft := cc.NewFileTransfer(hotline.FileDownload, "/root", []byte("f"), nil, nil)
	srv.ClientMgr.Delete(cc.ID) // Disconnect from another goroutine has begun

	_, err := cc.QueueDownload(ft)

	assert.ErrorIs(t, err, ErrTransferOwnerGone)
	assert.ErrorIs(t, srv.Downloads.Wait(context.Background(), ft), ErrTransferOwnerGone)
	_, err = srv.FileTransferMgr.Claim(ft.RefNum)
	assert.ErrorIs(t, err, ErrTransferUnknown, "the reference number is withdrawn")

	other := newQueueTestClient(srv)
	_, position := queueDownload(t, other, "o")
	assert.Zero(t, position, "the slot is still free")
}

// One session may have only so many downloads waiting.
func TestDownloadQueue_WaitingCapPerClient(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	a, b := newQueueTestClient(srv), newQueueTestClient(srv)
	queueDownload(t, a, "holds the slot")
	for range maxWaitingPerClient {
		queueDownload(t, b, "w")
	}

	ft := b.NewFileTransfer(hotline.FileDownload, "/root", []byte("one too many"), nil, nil)
	_, err := b.QueueDownload(ft)

	assert.ErrorIs(t, err, ErrDownloadQueueFull)
	_, err = srv.FileTransferMgr.Claim(ft.RefNum)
	assert.ErrorIs(t, err, ErrTransferUnknown, "the refused download's reference number is withdrawn")
	assert.Len(t, srv.Downloads.Waiting(b), maxWaitingPerClient)
	_, position := queueDownload(t, a, "other sessions are unaffected")
	assert.Equal(t, maxWaitingPerClient+1, position)
}

// A queued download keeps its reference number for as long as it waits, and gets the full
// lifetime from the moment it gets a slot.
func TestDownloadQueue_PendingLifetimeStartsWithSlot(t *testing.T) {
	ftm, clock, a := newExpiryTestMgr()
	srv := a.Server
	srv.ClientMgr = NewMemClientMgr()
	srv.Downloads = NewDownloadQueue(1, 0, nil)
	b := &ClientConn{Server: srv, ClientFileTransferMgr: NewClientFileTransferMgr()}
	srv.ClientMgr.Add(a)
	srv.ClientMgr.Add(b)

	running, _ := queueDownload(t, a, "running")
	_, err := ftm.Claim(running.RefNum)
	require.NoError(t, err)
	b1, _ := queueDownload(t, b, "b1")
	b2, _ := queueDownload(t, b, "b2")

	clock.advance(time.Hour)
	queueDownload(t, a, "a2") // sweeps; waiting downloads are kept
	require.Contains(t, ftm.fileTransfers, FileTransferID(b1.RefNum))
	require.Contains(t, ftm.fileTransfers, FileTransferID(b2.RefNum))

	srv.Downloads.Release(running)
	require.True(t, isReady(b1))
	got, err := ftm.Claim(b1.RefNum)
	require.NoError(t, err, "a download that just got its slot is not expired, however long it waited")
	srv.Downloads.Release(got)
	require.True(t, isReady(b2))

	clock.advance(defaultPendingTransferTTL)
	_, err = ftm.Claim(b2.RefNum)
	assert.ErrorIs(t, err, ErrTransferExpired, "the slot's lifetime ran out")
	assert.Empty(t, srv.Downloads.Waiting(a), "the expired download gave up its slot to a2")
}

func TestDownloadQueue_RemovePendingFreesSlot(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	a, b := newQueueTestClient(srv), newQueueTestClient(srv)
	queueDownload(t, a, "unclaimed")
	b1, _ := queueDownload(t, b, "b1")

	srv.FileTransferMgr.RemovePending(a)

	assert.True(t, isReady(b1))
}

func TestClientConn_String_WaitingDownloads(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	cc := newQueueTestClient(srv)
	queueDownload(t, cc, "Started")
	queueDownload(t, cc, "Queued")

	info := cc.String()

	downloads, waiting, ok := bytes.Cut([]byte(info), []byte("Waiting Downloads"))
	require.True(t, ok)
	assert.Contains(t, string(downloads), "Started")
	assert.NotContains(t, string(downloads), "Queued")
	assert.Contains(t, string(waiting), "Queued")
	assert.NotContains(t, string(waiting), "Started")
}

// syncBuffer is a bytes.Buffer safe for one writer and a concurrent reader.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

// startQueuedTransfer serves ft's transfer connection in the background.
func startQueuedTransfer(t *testing.T, srv *Server, ctx context.Context, ft *FileTransfer) (*syncBuffer, <-chan error) {
	t.Helper()
	var header bytes.Buffer
	require.NoError(t, binary.Write(&header, binary.BigEndian, transfer{Protocol: hotline.HTXF, ReferenceNumber: ft.RefNum}))
	payload := &syncBuffer{}
	done := make(chan error, 1)
	go func() { done <- srv.handleFileTransfer(ctx, readWriter{r: &header, w: payload}) }()
	return payload, done
}

// A queued download's connection waits, sending nothing, until a slot is free, then streams.
func TestHandleFileTransfer_QueuedDownloadWaitsForSlot(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), []byte("hello"), 0o644))
	srv, err := NewServer(WithConfig(Config{MaxDownloads: 1}), WithLogger(NewTestLogger()))
	require.NoError(t, err)
	a, b := newQueueTestClient(srv), newQueueTestClient(srv)

	first := a.NewFileTransfer(hotline.FileDownload, root, []byte("file.txt"), nil, nil)
	_, err = a.QueueDownload(first)
	require.NoError(t, err)
	queued := b.NewFileTransfer(hotline.FileDownload, root, []byte("file.txt"), nil, nil)
	position, err := b.QueueDownload(queued)
	require.NoError(t, err)
	require.Equal(t, 1, position)
	srv.Downloads.Announce(b)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	payload, done := startQueuedTransfer(t, srv, ctx, queued)

	time.Sleep(50 * time.Millisecond)
	assert.Zero(t, payload.Len(), "nothing is sent while the download waits")
	select {
	case err := <-done:
		t.Fatalf("transfer ended while queued: %v", err)
	default:
	}

	srv.Downloads.Release(first)

	require.Eventually(t, func() bool { return payload.Len() > 0 }, 2*time.Second, 5*time.Millisecond)
	cancel() // Skip the legacy transfer-close delay once the data is out.
	assert.NoError(t, <-done)
	assert.Equal(t, map[FileTransferID][]int{queued.RefNum: {0}}, sentPositions(t, b))
	assert.Zero(t, srv.Stats.Get(StatWaitingDownloads))
}

// A queued download's connection ends when its owner disconnects, or when the server stops.
func TestHandleFileTransfer_QueuedDownloadEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*Server, *ClientConn, context.CancelFunc)
		want error
	}{
		{"owner disconnects", func(s *Server, cc *ClientConn, _ context.CancelFunc) { s.Downloads.CancelClient(cc) }, ErrTransferOwnerGone},
		{"server stops", func(_ *Server, _ *ClientConn, cancel context.CancelFunc) { cancel() }, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := NewServer(WithConfig(Config{MaxDownloads: 1}), WithLogger(NewTestLogger()))
			require.NoError(t, err)
			a, b := newQueueTestClient(srv), newQueueTestClient(srv)
			queueDownload(t, a, "holds the slot")
			queued, _ := queueDownload(t, b, "waits")

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			payload, done := startQueuedTransfer(t, srv, ctx, queued)
			time.Sleep(20 * time.Millisecond)

			tc.end(srv, b, cancel)
			time.Sleep(20 * time.Millisecond) // let the wait end for tc's reason first
			cancel()                          // Skip the legacy transfer-close delay.

			select {
			case err := <-done:
				assert.ErrorIs(t, err, tc.want)
			case <-time.After(2 * time.Second):
				t.Fatal("queued transfer did not end")
			}
			assert.Zero(t, payload.Len())
		})
	}
}

// A download that gets its slot but is never claimed gives the slot up after the claim timeout.
func TestDownloadQueue_UnclaimedSlotIsFreed(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	srv.Downloads.claimTimeout = 30 * time.Millisecond
	a, b := newQueueTestClient(srv), newQueueTestClient(srv)
	abandoned, _ := queueDownload(t, a, "never claimed")
	next, _ := queueDownload(t, b, "next")

	require.Eventually(t, func() bool { return isReady(next) }, 2*time.Second, 5*time.Millisecond)
	_, err := srv.FileTransferMgr.Claim(abandoned.RefNum)
	assert.ErrorIs(t, err, ErrTransferUnknown, "the unclaimed reference number is withdrawn")
	assert.Empty(t, a.ClientFileTransferMgr.Get(hotline.FileDownload))
	assert.Equal(t, map[FileTransferID][]int{next.RefNum: {0}}, sentPositions(t, b))

	// A download claimed in time keeps its slot.
	got, err := srv.FileTransferMgr.Claim(next.RefNum)
	require.NoError(t, err)
	behind, _ := queueDownload(t, a, "behind")
	time.Sleep(100 * time.Millisecond)
	assert.False(t, isReady(behind), "the claimed download still holds the slot")
	srv.Downloads.Release(got)
	assert.True(t, isReady(behind))
}

// Withdraw removes only the transfer it is given, never a later one that drew the same number.
func TestMemFileTransferMgr_WithdrawChecksIdentity(t *testing.T) {
	ftm := NewMemFileTransferMgr()
	ftm.readRand = func(b []byte) { copy(b, []byte{7, 7, 7, 7}) }
	cc := &ClientConn{ClientFileTransferMgr: NewClientFileTransferMgr()}
	cc.Server = &Server{FileTransferMgr: ftm}

	old := cc.NewFileTransfer(hotline.FileDownload, "/root", []byte("old"), nil, nil)
	_, err := ftm.Claim(old.RefNum)
	require.NoError(t, err)
	reused := cc.NewFileTransfer(hotline.FileDownload, "/root", []byte("reused"), nil, nil)
	require.Equal(t, old.RefNum, reused.RefNum)

	assert.False(t, ftm.Withdraw(old))
	got, err := ftm.Claim(reused.RefNum)
	require.NoError(t, err, "the later transfer is untouched")
	assert.Equal(t, reused, got)
	assert.False(t, ftm.Withdraw(reused), "a claimed transfer is no longer pending")
}

// A session that ends while its download waits gets nothing, even if the slot comes free first.
func TestHandleFileTransfer_OwnerGoneAfterWait(t *testing.T) {
	srv, err := NewServer(WithConfig(Config{MaxDownloads: 1}), WithLogger(NewTestLogger()))
	require.NoError(t, err)
	a, b := newQueueTestClient(srv), newQueueTestClient(srv)
	holder, _ := queueDownload(t, a, "holds the slot")
	queued, _ := queueDownload(t, b, "waits")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	payload, done := startQueuedTransfer(t, srv, ctx, queued)
	time.Sleep(20 * time.Millisecond)

	srv.ClientMgr.Delete(b.ID) // kicked; Disconnect has not reached the queue yet
	srv.Downloads.Release(holder)
	time.Sleep(20 * time.Millisecond)
	cancel() // Skip the legacy transfer-close delay.

	select {
	case err := <-done:
		assert.ErrorIs(t, err, ErrTransferOwnerGone)
	case <-time.After(2 * time.Second):
		t.Fatal("transfer did not end")
	}
	assert.Zero(t, payload.Len())
}
