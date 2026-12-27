package mobius

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requestPart is a header and the bytes of a body behind it.
func requestPart(typ hotline.TranType, id uint32, total int, body []byte) []byte {
	b := []byte{0, 0}
	b = binary.BigEndian.AppendUint16(b, uint16(typ))
	b = binary.BigEndian.AppendUint32(b, id)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint32(b, uint32(total))
	b = binary.BigEndian.AppendUint32(b, uint32(len(body)))
	return append(b, body...)
}

// chatBody is the body of a chat line: the field count and one data field.
func chatBody(t *testing.T, text string) []byte {
	t.Helper()
	return serializeTransaction(t, NewTransaction(hotline.TranChatSend, 0, hotline.NewField(hotline.FieldData, []byte(text))))[requestHeaderLen:]
}

// oneByteReader hands a stream over a byte at a time, so that every part arrives in pieces.
type oneByteReader struct{ r io.Reader }

func (o oneByteReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return o.r.Read(p[:1])
}

// assemble splits stream with a and returns the requests and the error the scanner ended with.
func assemble(t *testing.T, a *hotline.TransactionAssembler, stream []byte) ([]Transaction, error) {
	t.Helper()
	s := bufio.NewScanner(oneByteReader{bytes.NewReader(stream)})
	s.Buffer(make([]byte, 0, 4096), maxRequestSize)
	s.Split(a.Split)
	var got []Transaction
	for s.Scan() {
		var tr Transaction
		require.NoError(t, tr.UnmarshalBinary(s.Bytes()))
		got = append(got, tr)
	}
	return got, s.Err()
}

func framingReason(t *testing.T, err error) string {
	t.Helper()
	var framing *hotline.TransactionFramingError
	require.ErrorAs(t, err, &framing)
	return framing.Reason
}

// The library's tests cover how parts are joined. These are the limits the server sets.
func TestRequestAssembler_limits(t *testing.T) {
	chat := hotline.TranChatSend
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	const total = maxRequestSize - requestHeaderLen

	t.Run("a total above the limit is refused at its header", func(t *testing.T) {
		header := requestPart(chat, 7, total+1, nil)
		binary.BigEndian.PutUint32(header[16:20], 4)
		_, _, err := newRequestAssembler().Split(header, false)
		assert.Equal(t, "transaction_too_large", framingReason(t, err))
	})

	t.Run("unfinished requests count together", func(t *testing.T) {
		most := make([]byte, total-1)
		_, err := assemble(t, newRequestAssembler(), join(requestPart(chat, 1, total, most), requestPart(chat, 2, total, most[:2])))
		assert.Equal(t, "transaction_too_large", framingReason(t, err))
	})

	t.Run("a request of the largest size may come in parts, time and again", func(t *testing.T) {
		large := serializeTransaction(t, NewTransaction(chat, 0, hotline.NewField(hotline.FieldData, make([]byte, total-6))))[requestHeaderLen:]
		require.Len(t, large, total)
		var stream []byte
		for id := uint32(1); id <= 3; id++ {
			stream = append(stream, requestPart(chat, id, total, large[:total-1])...)
			stream = append(stream, requestPart(chat, id, total, large[total-1:])...)
		}
		got, err := assemble(t, newRequestAssembler(), stream)
		require.NoError(t, err)
		assert.Len(t, got, 3)
	})

	t.Run("no more than 16 unfinished requests", func(t *testing.T) {
		body := chatBody(t, "sent in parts of one transaction")
		var stream []byte
		for id := uint32(1); id <= 17; id++ {
			stream = append(stream, requestPart(chat, id, len(body), body[:15])...)
		}
		_, err := assemble(t, newRequestAssembler(), stream[:16*(requestHeaderLen+15)])
		require.NoError(t, err)
		_, err = assemble(t, newRequestAssembler(), stream)
		assert.Equal(t, "too_many_unfinished_transactions", framingReason(t, err))
	})
}

// A logged-in client's request is handled when it arrives in parts, around another request.
func TestServer_handleNewConnection_requestInParts(t *testing.T) {
	srv := newLoginTestServer(map[string]*Account{"guest": accountWithPassword(t, "guest", "")})
	var handled []string
	srv.handlers = map[hotline.TranType]HandlerFunc{
		hotline.TranChatSend: func(_ *ClientConn, tr *Transaction) []Transaction {
			handled = append(handled, string(tr.Field(hotline.FieldData).Data))
			return nil
		},
	}
	conn := &scriptedConn{in: loginInput(t, "guest", "",
		hotline.NewField(hotline.FieldUserName, []byte("Carol")),
		hotline.NewField(hotline.FieldUserIconID, []byte{0, 128}),
	)}
	body, between := chatBody(t, "sent in parts of one transaction"), chatBody(t, "between")
	conn.in.Write(requestPart(hotline.TranChatSend, 7, len(body), body[:15]))
	conn.in.Write(requestPart(hotline.TranChatSend, 8, len(between), between))
	conn.in.Write(requestPart(hotline.TranChatSend, 7, len(body), body[15:]))

	require.NoError(t, srv.handleNewConnection(context.Background(), conn, "192.0.2.1:1234"))
	srv.connWG.Wait()
	assert.Equal(t, []string{"between", "sent in parts of one transaction"}, handled)
}
