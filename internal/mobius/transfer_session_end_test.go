package mobius

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Disconnecting a user cancels the transfers that have a connection, and says why. Those that
// have none yet are dropped.
func TestDisconnectCancelsTransfers(t *testing.T) {
	srv := newQueueTestServer(0, 0)
	cc := newQueueTestClient(srv)
	cc.Connection = &nopCloserRWC{Buffer: &bytes.Buffer{}}
	other := newQueueTestClient(srv)
	claimed := cc.NewFileTransfer(FileUpload, "/root", []byte("a"), nil, nil)
	_, err := srv.FileTransferMgr.Claim(claimed.RefNum)
	require.NoError(t, err)
	pending := cc.NewFileTransfer(FolderDownload, "/root", []byte("b"), nil, nil)
	untouched := other.NewFileTransfer(FileUpload, "/root", []byte("c"), nil, nil)

	cc.Disconnect()

	assert.ErrorIs(t, context.Cause(claimed.ctx), ErrTransferSessionEnded)
	_, err = srv.FileTransferMgr.Claim(pending.RefNum)
	assert.ErrorIs(t, err, ErrTransferUnknown, "a transfer without a connection gets none")
	assert.NoError(t, untouched.ctx.Err(), "another session's transfer")
}

// A session that ends because its connection closed leaves its uploads to finish, unless the
// server was ending the session, whose client may have closed the connection first.
func TestSessionEndLeavesUploadsRunning(t *testing.T) {
	for _, dismissed := range []bool{false, true} {
		srv := newQueueTestServer(0, 0)
		cc := newQueueTestClient(srv)
		cc.Connection = &nopCloserRWC{Buffer: &bytes.Buffer{}}
		transfers := map[FileTransferType]*FileTransfer{}
		for _, ftType := range []FileTransferType{FileUpload, FolderUpload, FileDownload, FolderDownload} {
			transfers[ftType] = cc.NewFileTransfer(ftType, "/root", []byte("a"), nil, nil)
			_, err := srv.FileTransferMgr.Claim(transfers[ftType].RefNum)
			require.NoError(t, err)
		}
		pending := cc.NewFileTransfer(FileUpload, "/root", []byte("b"), nil, nil)

		if dismissed {
			cc.dismiss()
		}
		cc.sessionEnded()

		for _, ftType := range []FileTransferType{FileDownload, FolderDownload} {
			assert.ErrorIs(t, context.Cause(transfers[ftType].ctx), ErrTransferSessionEnded, "%v", ftType)
		}
		for _, ftType := range []FileTransferType{FileUpload, FolderUpload} {
			if dismissed {
				assert.ErrorIs(t, context.Cause(transfers[ftType].ctx), ErrTransferSessionEnded, "%v", ftType)
			} else {
				assert.NoError(t, transfers[ftType].ctx.Err(), "%v", ftType)
			}
		}
		_, err := srv.FileTransferMgr.Claim(pending.RefNum)
		assert.ErrorIs(t, err, ErrTransferUnknown, "an upload without a connection gets none")
	}
}

// startSlowUpload has a guest ask to upload slow.txt into Uploads and send all but its last
// bytes. It returns the guest, the transfer connection and the bytes still to send.
func startSlowUpload(t *testing.T, s *e2eServer) (*e2eClient, net.Conn, []byte) {
	t.Helper()
	dir := filepath.Join(s.cfgDir, "Files", "Uploads")
	require.NoError(t, os.MkdirAll(dir, 0755))
	uploader := connectE2ENamed(t, s.addr, "uploader", "guest", "")

	payload := buildUploadFFO("slow.txt", []byte("uploaded by the e2e suite"))
	reply := uploader.roundTrip(newReq(hotline.TranUploadFile,
		hotline.NewField(hotline.FieldFileName, []byte("slow.txt")),
		hotline.NewField(hotline.FieldFilePath, encodeFilePath("Uploads")),
		hotline.NewField(hotline.FieldTransferSize, u32(uint32(len(payload)))),
	))
	require.False(t, isError(reply))
	var ref [4]byte
	copy(ref[:], reply.Field(hotline.FieldRefNum).Data)

	conn, err := net.DialTimeout("tcp", s.xferAddr, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.Write(append(htxfHeader(ref, uint32(len(payload))), payload[:len(payload)-5]...))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return s.srv.uploads.activeIn(dir) },
		5*time.Second, time.Millisecond, "the upload is under way")
	return uploader, conn, payload[len(payload)-5:]
}

// Over the wire: a client may close its session before the server has read all of an upload
// that it has sent. The upload goes on to its end.
func TestE2E_UploadOutlivesItsSession(t *testing.T) {
	s := startE2EServer(t)
	uploader, conn, rest := startSlowUpload(t, s)

	require.NoError(t, uploader.client.Close())
	require.Eventually(t, func() bool { return len(s.srv.ClientMgr.List()) == 0 },
		5*time.Second, time.Millisecond, "the session has ended")

	_, err := conn.Write(rest)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	dir := filepath.Join(s.cfgDir, "Files", "Uploads")
	require.Eventually(t, func() bool { return !s.srv.uploads.activeIn(dir) },
		5*time.Second, time.Millisecond, "the upload has ended")
	got, err := os.ReadFile(filepath.Join(dir, "slow.txt"))
	require.NoError(t, err, "the upload arrived whole")
	assert.Equal(t, "uploaded by the e2e suite", string(got))
}

// Over the wire: an upload that has stalled ends when its user is disconnected, so that the
// folder it saves into can be renamed again. What had arrived is kept for the upload to be
// resumed.
func TestE2E_UploadEndsWhenItsUserIsDisconnected(t *testing.T) {
	s := startE2EServer(t)
	_, conn, _ := startSlowUpload(t, s)
	var uploaderID hotline.ClientID
	for _, c := range s.srv.ClientMgr.List() {
		uploaderID = c.ID
	}
	admin := connectE2ENamed(t, s.addr, "admin", e2eAdminLogin, e2eAdminPass)

	rename := func() hotline.Transaction {
		return admin.roundTrip(newReq(hotline.TranSetFileInfo,
			hotline.NewField(hotline.FieldFileName, []byte("Uploads")),
			hotline.NewField(hotline.FieldFilePath, []byte{}),
			hotline.NewField(hotline.FieldFileNewName, []byte("Renamed")),
		))
	}
	require.True(t, isError(rename()), "the folder keeps its name during the upload")

	require.False(t, isError(admin.roundTrip(newReq(hotline.TranDisconnectUser,
		hotline.NewField(hotline.FieldUserID, uploaderID.Bytes())))))

	// The server closes the transfer connection, which the client had left open.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err := io.ReadAll(conn)
	require.ErrorIs(t, err, syscall.ECONNRESET, "the incomplete upload must not end with a successful EOF")
	dir := filepath.Join(s.cfgDir, "Files", "Uploads")
	require.Eventually(t, func() bool { return !s.srv.uploads.activeIn(dir) },
		5*time.Second, time.Millisecond, "the upload has ended")

	require.False(t, isError(rename()))
	_, err = os.Stat(filepath.Join(s.cfgDir, "Files", "Renamed", "slow.txt"+IncompleteFileSuffix))
	assert.NoError(t, err, "the partial file is kept")
}
