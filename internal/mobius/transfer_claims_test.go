package mobius

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jhalter/mobius/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
}
