package mobius

import (
	"encoding/binary"
	"testing"

	"github.com/jhalter/mobius/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With every download slot taken, a new download is told its queue position in the reply, waits
// on its transfer connection, and is told by Download Info when it may start.
func TestE2E_DownloadQueue(t *testing.T) {
	s := startE2EServerWith(t, func(cfg *hotline.Config) { cfg.MaxDownloads = 1 })
	first := connectE2ENamed(t, s.addr, "first", "guest", "")
	second := connectE2ENamed(t, s.addr, "second", "guest", "")

	download := func(c *e2eClient) (ref [4]byte, waiting uint16) {
		reply := c.roundTrip(newReq(hotline.TranDownloadFile,
			hotline.NewField(hotline.FieldFileName, []byte("testfile.txt")),
			hotline.NewField(hotline.FieldFilePath, []byte{}),
		))
		require.False(t, isError(reply))
		copy(ref[:], reply.GetField(hotline.FieldRefNum).Data)
		return ref, binary.BigEndian.Uint16(reply.GetField(hotline.FieldWaitingCount).Data)
	}

	firstRef, firstWaiting := download(first)
	secondRef, secondWaiting := download(second)
	assert.Zero(t, firstWaiting)
	assert.Equal(t, uint16(1), secondWaiting)

	// The queued client connects at once and waits on the open connection.
	queuedData := make(chan []byte, 1)
	go func() { queuedData <- downloadOverTransferPort(t, s.xferAddr, secondRef) }()

	firstData := downloadOverTransferPort(t, s.xferAddr, firstRef)
	require.NotEmpty(t, firstData)

	info := second.waitFor(hotline.TranDownloadInfo)
	assert.Equal(t, secondRef[:], info.GetField(hotline.FieldRefNum).Data)
	assert.Equal(t, []byte{0, 0}, info.GetField(hotline.FieldWaitingCount).Data)

	assert.Equal(t, firstData, <-queuedData, "the queued download completes once the slot is free")
}

// A session may keep only so many downloads waiting; the next request gets an error reply.
func TestE2E_DownloadQueueWaitingCap(t *testing.T) {
	s := startE2EServerWith(t, func(cfg *hotline.Config) { cfg.MaxDownloads = 1 })
	c := connectE2ENamed(t, s.addr, "greedy", "guest", "")

	request := func() hotline.Transaction {
		return c.roundTrip(newReq(hotline.TranDownloadFile,
			hotline.NewField(hotline.FieldFileName, []byte("testfile.txt")),
			hotline.NewField(hotline.FieldFilePath, []byte{}),
		))
	}

	require.False(t, isError(request()), "the first download takes the only slot")
	for i := 1; i <= 50; i++ {
		reply := request()
		require.False(t, isError(reply))
		require.Equal(t, uint16(i), binary.BigEndian.Uint16(reply.GetField(hotline.FieldWaitingCount).Data))
	}

	refused := request()
	assert.True(t, isError(refused))
	assert.Equal(t, ErrMsgDownloadQueueFull, string(refused.GetField(hotline.FieldError).Data))
	assert.Len(t, s.srv.Downloads.Waiting(s.srv.ClientMgr.List()[0]), 50)
}
