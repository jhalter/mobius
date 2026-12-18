package mobius

import (
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jhalter/mobius/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/charmap"
)

// requestDownload asks for testfile.txt and returns the reference number from the reply.
func requestDownload(t *testing.T, c *e2eClient) [4]byte {
	t.Helper()
	reply := c.roundTrip(newReq(hotline.TranDownloadFile,
		hotline.NewField(hotline.FieldFileName, []byte("testfile.txt")),
		hotline.NewField(hotline.FieldFilePath, []byte{}),
	))
	require.False(t, isError(reply))
	var refNum [4]byte
	copy(refNum[:], reply.GetField(hotline.FieldRefNum).Data)
	return refNum
}

// waitForSessionEnd blocks until the server no longer lists a session named name.
func waitForSessionEnd(t *testing.T, s *e2eServer, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, c := range s.srv.ClientMgr.List() {
			if string(c.GetUserName()) == name {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond)
}

func TestE2E_TransferReferenceNumbers(t *testing.T) {
	s := startE2EServer(t)

	t.Run("a reference number works once", func(t *testing.T) {
		c := connectE2ENamed(t, s.addr, "once", "guest", "")
		refNum := requestDownload(t, c)
		assert.NotEmpty(t, downloadOverTransferPort(t, s.xferAddr, refNum))
		assert.Empty(t, downloadOverTransferPort(t, s.xferAddr, refNum), "the number was used up")
	})

	t.Run("concurrent connections with one number get one transfer", func(t *testing.T) {
		c := connectE2ENamed(t, s.addr, "racer", "guest", "")
		refNum := requestDownload(t, c)

		const conns = 4
		results := make([][]byte, conns)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range conns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				conn, err := net.DialTimeout("tcp", s.xferAddr, 5*time.Second)
				if !assert.NoError(t, err) {
					return
				}
				defer func() { _ = conn.Close() }()
				<-start
				if _, err := conn.Write(htxfHeader(refNum, 0)); err != nil {
					return
				}
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				results[i], _ = io.ReadAll(conn)
			}()
		}
		close(start)
		wg.Wait()

		served := 0
		for _, r := range results {
			if len(r) > 0 {
				served++
			}
		}
		assert.Equal(t, 1, served)
	})

	t.Run("disconnecting invalidates pending numbers", func(t *testing.T) {
		c := connectE2ENamed(t, s.addr, "leaver", "guest", "")
		refNum := requestDownload(t, c)
		require.NoError(t, c.client.Disconnect())
		waitForSessionEnd(t, s, "leaver")

		assert.Empty(t, downloadOverTransferPort(t, s.xferAddr, refNum))
	})

	t.Run("a kicked user's pending numbers stop working", func(t *testing.T) {
		victim := connectE2ENamed(t, s.addr, "victim", "guest", "")
		refNum := requestDownload(t, victim)

		admin := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)
		victimID := findUserID(t, admin.roundTrip(newReq(hotline.TranGetUserNameList)), "victim")
		// The e2e dispatcher has no handler for this reply type, so send without waiting for it.
		require.NoError(t, admin.client.Send(newReq(hotline.TranDisconnectUser, hotline.NewField(hotline.FieldUserID, victimID[:]))))
		waitForSessionEnd(t, s, "victim")

		assert.Empty(t, downloadOverTransferPort(t, s.xferAddr, refNum))
	})
}

// inspectingTransferMgr calls inspect with each transfer at the moment it is registered.
type inspectingTransferMgr struct {
	hotline.FileTransferMgr
	inspect func(*hotline.FileTransfer)
}

func (m inspectingTransferMgr) Add(ft *hotline.FileTransfer) {
	m.inspect(ft)
	m.FileTransferMgr.Add(ft)
}

// A download is fully configured before its reference number becomes claimable.
func TestHandleDownloadFile_RegistersCompleteTransfer(t *testing.T) {
	frd := hotline.FileResumeData{
		ForkCount: [2]byte{0, 2},
		ForkInfoList: []hotline.ForkInfoList{
			{Fork: hotline.ForkTypeDATA, DataSize: [4]byte{0, 0, 0x01, 0x00}},
			{Fork: hotline.ForkTypeMACR},
		},
	}
	resumeData, err := frd.BinaryMarshal()
	require.NoError(t, err)

	var registered []*hotline.FileTransfer
	cc := &hotline.ClientConn{
		ClientFileTransferMgr: hotline.NewClientFileTransferMgr(),
		Account:               &hotline.Account{},
		Server: &hotline.Server{
			TextDecoder: charmap.Macintosh.NewDecoder(),
			TextEncoder: charmap.Macintosh.NewEncoder(),
			FS:          &hotline.OSFileStore{},
			FileTransferMgr: inspectingTransferMgr{
				FileTransferMgr: hotline.NewMemFileTransferMgr(),
				inspect: func(ft *hotline.FileTransfer) {
					// Copy what is visible at registration time.
					snapshot := *ft
					registered = append(registered, &snapshot)
				},
			},
			Config: hotline.Config{
				FileRoot: func() string { path, _ := os.Getwd(); return path + "/test/config/Files" }(),
			},
		},
	}
	cc.Account.Access.Set(hotline.AccessDownloadFile)

	tr := hotline.NewTransaction(hotline.TranDownloadFile, [2]byte{0, 1},
		hotline.NewField(hotline.FieldFileName, []byte("testfile-1k")),
		hotline.NewField(hotline.FieldFilePath, []byte{0x00, 0x00}),
		hotline.NewField(hotline.FieldFileResumeData, resumeData),
		hotline.NewField(hotline.FieldFileTransferOptions, []byte{0x00, 0x02}),
	)
	res := HandleDownloadFile(cc, &tr)
	require.Len(t, res, 1)
	require.False(t, isError(res[0]))

	require.Len(t, registered, 1)
	require.NotNil(t, registered[0].FileResumeData, "resume data is set before registration")
	assert.Equal(t, frd.ForkInfoList[0].DataSize, registered[0].FileResumeData.ForkInfoList[0].DataSize)
	assert.Equal(t, []byte{0x00, 0x02}, registered[0].Options, "options are set before registration")
}
