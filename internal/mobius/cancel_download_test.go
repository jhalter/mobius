package mobius

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func cancelRequest(ref []byte) *Transaction {
	t := NewTransaction(hotline.TranCancelDownload, 1, hotline.NewField(hotline.FieldRefNum, ref))
	return &t
}

func requireEmptyReply(t *testing.T, res []Transaction) {
	t.Helper()
	require.Len(t, res, 1)
	assert.True(t, res[0].IsReply)
	assert.Zero(t, res[0].ErrorCode)
	assert.Empty(t, res[0].Fields)
}

func TestHandleCancelDownload_Waiting(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	a, b, c := newQueueTestClient(srv), newQueueTestClient(srv), newQueueTestClient(srv)
	_, _ = queueDownload(t, a, "a")
	waiting, position := queueDownload(t, b, "b")
	require.Equal(t, 1, position)
	behind, position := queueDownload(t, c, "c")
	require.Equal(t, 2, position)

	requireEmptyReply(t, HandleCancelDownload(b, cancelRequest(waiting.RefNum[:])))

	assert.Empty(t, srv.Downloads.Waiting(b))
	assert.Equal(t, map[FileTransferID][]int{behind.RefNum: {1}}, sentPositions(t, c), "the next in line moves up")
	assert.Empty(t, sentPositions(t, b))
	_, err := srv.FileTransferMgr.Claim(waiting.RefNum)
	assert.ErrorIs(t, err, ErrTransferUnknown, "the reference number stops working")
}

// Cancelling a download that has its slot but no connection yet frees the slot at once.
func TestHandleCancelDownload_NotStarted(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	a, b := newQueueTestClient(srv), newQueueTestClient(srv)
	first, _ := queueDownload(t, a, "a")
	second, _ := queueDownload(t, b, "b")

	requireEmptyReply(t, HandleCancelDownload(a, cancelRequest(first.RefNum[:])))
	assert.True(t, isReady(second))
}

func TestHandleCancelDownload_Ignored(t *testing.T) {
	srv := newQueueTestServer(1, 0)
	a, b := newQueueTestClient(srv), newQueueTestClient(srv)
	mine, _ := queueDownload(t, a, "a")
	upload := a.NewFileTransfer(FileUpload, "/root", []byte("up"), nil, []byte{0, 0, 0, 1})

	for name, ref := range map[string][]byte{
		"another client's download": mine.RefNum[:],
		"zero":                      {0, 0, 0, 0},
		"wrong length":              {1},
		"missing":                   nil,
	} {
		t.Run(name, func(t *testing.T) {
			requireEmptyReply(t, HandleCancelDownload(b, cancelRequest(ref)))
		})
	}
	requireEmptyReply(t, HandleCancelDownload(a, cancelRequest(upload.RefNum[:])))

	for _, ft := range []*FileTransfer{mine, upload} {
		_, err := srv.FileTransferMgr.Claim(ft.RefNum)
		assert.NoError(t, err, "the transfer is untouched")
	}
}

// A download cancelled just after its connection claims it does not start.
func TestCancelDownload_AfterClaim(t *testing.T) {
	srv := newQueueTestServer(0, 0)
	cc := newQueueTestClient(srv)
	ft := cc.NewFileTransfer(FileDownload, "/root", []byte("a"), nil, []byte{0, 0, 0, 1})
	claimed, err := srv.FileTransferMgr.Claim(ft.RefNum)
	require.NoError(t, err)

	require.True(t, cc.CancelDownload(ft.RefNum))
	select {
	case <-claimed.cancelled():
	default:
		t.Fatal("the claimed transfer was not cancelled")
	}
}

// Over the wire: cancelling closes the connection of a download that waits for a slot, and of
// one that is being sent, and frees the slot for the next.
func TestE2E_CancelDownload(t *testing.T) {
	s := startE2EServerWith(t, func(cfg *Config) { cfg.MaxDownloads = 1 })
	c := connectE2ENamed(t, s.addr, "changeable", "guest", "")

	request := func(tranType hotline.TranType, name string) (ref [4]byte) {
		reply := c.roundTrip(newReq(tranType,
			hotline.NewField(hotline.FieldFileName, []byte(name)),
			hotline.NewField(hotline.FieldFilePath, []byte{}),
		))
		require.False(t, isError(reply))
		copy(ref[:], reply.Field(hotline.FieldRefNum).Data)
		return ref
	}
	open := func(ref [4]byte) net.Conn {
		conn, err := net.DialTimeout("tcp", s.xferAddr, 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		_, err = conn.Write(htxfHeader(ref, 0))
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			mgr := s.srv.FileTransferMgr.(*MemFileTransferMgr)
			mgr.mu.Lock()
			defer mgr.mu.Unlock()
			_, pending := mgr.fileTransfers[ref]
			return !pending
		}, 5*time.Second, time.Millisecond, "the connection claims its transfer")
		return conn
	}
	cancel := func(ref [4]byte) {
		reply := c.roundTrip(newReq(hotline.TranCancelDownload, hotline.NewField(hotline.FieldRefNum, ref[:])))
		require.False(t, isError(reply))
		require.Empty(t, reply.Fields)
	}
	// The normal close is delayed by 3 seconds, so a prompt one is the cancel's.
	requireClosed := func(conn net.Conn) {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
		_, err := io.Copy(io.Discard, conn)
		require.False(t, isTimeout(err), "the connection was not closed")
	}

	// A folder download waits for the client's request for each item, so it stays in progress.
	active := request(hotline.TranDownloadFldr, "testdir")
	activeConn := open(active)
	waiting := request(hotline.TranDownloadFile, "testfile.txt")
	waitingConn := open(waiting)
	last := request(hotline.TranDownloadFile, "testfile.txt")

	cancel(waiting)
	requireClosed(waitingConn)
	cancel(active)
	requireClosed(activeConn)

	assert.NotEmpty(t, downloadOverTransferPort(t, s.xferAddr, last), "the last download gets the slot")
}
