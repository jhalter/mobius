package mobius

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Behaviour measured on Hotline Server 1.9.1 and 1.2.3 on 2026-12-26 with hlcheck
// (github.com/jhalter/hotline-compatability-check). Each test names the suite and step.

// login › login-admin-in-capitals: ADMIN logs in to admin.
func TestE2E_LoginInAnyCase(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2ENamed(t, s.addr, "alice", strings.ToUpper(e2eAdminLogin), e2eAdminPass)
	assert.Equal(t, []string{"alice"}, userNames(t, c))
	require.Len(t, s.srv.ClientMgr.List(), 1)
	assert.Equal(t, e2eAdminLogin, s.srv.ClientMgr.List()[0].GetAccount().Login, "the session has the login as the account is kept")
}

// login › a refused login: the others were told that user 0 had left. A connection whose login
// is refused never became a user, so nobody is told anything.
func TestE2E_RefusedLoginIsNotAnnounced(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	before := alice.received()

	_, err := hotline.Dial(t.Context(), s.addr, hotline.Config{Login: e2eAdminLogin, Password: "wrong", Logger: NewTestLogger()})
	require.Error(t, err)
	time.Sleep(200 * time.Millisecond) // for the refused connection to be closed
	assert.Equal(t, before, alice.received())
}

// agree › a second Agreed: 1.9.1 answers "Unknown transaction type!" and changes nothing.
// Mobius took the new name and announced the user again.
func TestE2E_SecondAgreedIsRefused(t *testing.T) {
	s := startE2EServer(t)
	alice := connectE2ENamed(t, s.addr, "alice", e2eAdminLogin, e2eAdminPass)
	waiting := connectWaiting(t, s)
	require.False(t, isError(waiting.roundTrip(newReq(hotline.TranAgreed, hotline.NewField(hotline.FieldUserName, []byte("bob"))))))
	alice.waitFor(hotline.TranNotifyChangeUser)
	before := alice.received()

	requireError(t, ErrMsgUnknownTransaction, waiting.roundTrip(newReq(hotline.TranAgreed, hotline.NewField(hotline.FieldUserName, []byte("mallory")))))
	assert.Equal(t, []string{"alice", "bob"}, userNames(t, alice))
	assert.Equal(t, before, alice.received(), "nobody is told of a user who was already there")
}

// kick › get-client-info-while-the-guest-downloads: 1.9.1 lists a download whose bytes have all
// been sent, at 100%, until the client closes the transfer's connection. Mobius dropped it from
// the list as soon as the last byte was written.
func TestE2E_SentDownloadIsListedUntilItsConnectionCloses(t *testing.T) {
	s := startE2EServer(t)
	c := connectE2ENamed(t, s.addr, "bob", e2eAdminLogin, e2eAdminPass)
	id := findUserID(t, c.roundTrip(newReq(hotline.TranGetUserNameList)), "bob")
	require.NoError(t, os.WriteFile(filepath.Join(s.cfgDir, "Files", "small.txt"), bytes.Repeat([]byte("x"), 64<<10), 0o644))

	reply := c.roundTrip(newReq(hotline.TranDownloadFile, hotline.NewField(hotline.FieldFileName, []byte("small.txt"))))
	require.False(t, isError(reply))
	conn, err := net.Dial("tcp", s.xferAddr)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.Write(htxfHeader([4]byte(reply.Field(hotline.FieldRefNum).Data), 0))
	require.NoError(t, err)
	size := binary.BigEndian.Uint32(reply.Field(hotline.FieldTransferSize).Data)
	_, err = io.ReadFull(conn, make([]byte, size)) // the whole file has arrived
	require.NoError(t, err)

	info := c.roundTrip(newReq(hotline.TranGetClientInfoText, hotline.NewField(hotline.FieldUserID, id.Bytes())))
	text := string(info.Field(hotline.FieldData).Data)
	assert.Contains(t, text, "File Downloads ---------\r\rsmall.txt             100% 64K\r")
	assert.True(t, strings.HasSuffix(text, "Waiting Downloads -------\r\rNone.\r"), "the text ends with one return")
	assert.False(t, strings.HasSuffix(text, "\r\r"))
}
