package mobius

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ending a session cancels its transfers that have a connection, and says why. Those that have
// none yet are dropped.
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

// Over the wire: an upload that has stalled ends when its session does, so that the folder it
// saves into can be renamed again. What had arrived is kept for the upload to be resumed.
func TestE2E_UploadEndsWithItsSession(t *testing.T) {
	s := startE2EServer(t)
	require.NoError(t, os.Mkdir(filepath.Join(s.cfgDir, "Files", "Dir"), 0755))
	uploader := connectE2ENamed(t, s.addr, "uploader", e2eAdminLogin, e2eAdminPass)
	admin := connectE2ENamed(t, s.addr, "admin", e2eAdminLogin, e2eAdminPass)

	payload := buildUploadFFO("slow.txt", []byte("uploaded by the e2e suite"))
	reply := uploader.roundTrip(newReq(hotline.TranUploadFile,
		hotline.NewField(hotline.FieldFileName, []byte("slow.txt")),
		hotline.NewField(hotline.FieldFilePath, encodeFilePath("Dir")),
		hotline.NewField(hotline.FieldTransferSize, u32(uint32(len(payload)))),
	))
	require.False(t, isError(reply))
	var ref [4]byte
	copy(ref[:], reply.Field(hotline.FieldRefNum).Data)

	// The upload sends all but its last bytes and then nothing more.
	conn, err := net.DialTimeout("tcp", s.xferAddr, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.Write(append(htxfHeader(ref, uint32(len(payload))), payload[:len(payload)-5]...))
	require.NoError(t, err)
	dir := filepath.Join(s.cfgDir, "Files", "Dir")
	require.Eventually(t, func() bool { return s.srv.uploads.activeIn(dir) },
		5*time.Second, time.Millisecond, "the upload is under way")

	rename := func() hotline.Transaction {
		return admin.roundTrip(newReq(hotline.TranSetFileInfo,
			hotline.NewField(hotline.FieldFileName, []byte("Dir")),
			hotline.NewField(hotline.FieldFilePath, []byte{}),
			hotline.NewField(hotline.FieldFileNewName, []byte("Renamed")),
		))
	}
	require.True(t, isError(rename()), "the folder keeps its name during the upload")

	require.NoError(t, uploader.client.Close())

	// The server closes the transfer connection, which the client had left open.
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadAll(conn)
	require.NoError(t, err, "the transfer connection was closed")
	require.Eventually(t, func() bool { return !s.srv.uploads.activeIn(dir) },
		5*time.Second, time.Millisecond, "the upload has ended")

	require.False(t, isError(rename()))
	_, err = os.Stat(filepath.Join(s.cfgDir, "Files", "Renamed", "slow.txt"+IncompleteFileSuffix))
	assert.NoError(t, err, "the partial file is kept")
}
