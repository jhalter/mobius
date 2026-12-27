package mobius

import (
	"bytes"
	"context"
	"testing"
	"testing/iotest"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// transferHeader is what a client sends to start the transfer refNum.
func transferHeader(t *testing.T, refNum [4]byte) []byte {
	t.Helper()
	b, err := hotline.TransferHeader{RefNum: refNum}.MarshalBinary()
	require.NoError(t, err)
	return b
}

// bannerTransferHeader is the header of a connection that fetches the banner.
func bannerTransferHeader(t *testing.T, refNum [4]byte) []byte {
	t.Helper()
	b, err := hotline.TransferHeader{RefNum: refNum, Type: hotline.TransferTypeBanner}.MarshalBinary()
	require.NoError(t, err)
	return b
}

// The header that starts a transfer connection can arrive in pieces, since TCP keeps no message
// boundaries.
func TestHandleFileTransfer_HeaderInPieces(t *testing.T) {
	srv, err := NewServer(WithConfig(Config{BannerFile: "banner.jpg"}), WithLogger(NewTestLogger()))
	require.NoError(t, err)
	srv.SetBanner([]byte("banner"))
	cc := &ClientConn{Server: srv, Account: &Account{Login: "guest"}, ClientFileTransferMgr: NewClientFileTransferMgr()}
	srv.ClientMgr.Add(cc)
	ft := cc.NewFileTransfer(BannerDownload, "", nil, nil, nil)

	var payload bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Skip the legacy transfer-close delay.
	err = srv.handleFileTransfer(ctx, readWriter{r: iotest.OneByteReader(bytes.NewReader(bannerTransferHeader(t, ft.RefNum))), w: &payload})

	require.NoError(t, err)
	assert.Equal(t, "banner", payload.String())
}
