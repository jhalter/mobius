package mobius

import (
	"bufio"
	"bytes"
	"strings"
	"testing"

	"github.com/jhalter/go-hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFitFieldText(t *testing.T) {
	post := func(n int) []byte { return []byte(strings.Repeat("x", n) + "\r--\r") }

	t.Run("text that fits is returned whole", func(t *testing.T) {
		text := bytes.Repeat([]byte("a"), maxFieldData)
		got, cut := fitFieldText(text, []byte("--\r"))
		assert.False(t, cut)
		assert.Equal(t, text, got)
	})

	t.Run("cuts after the last post that fits", func(t *testing.T) {
		text := bytes.Repeat(post(996), 70) // 70 posts of 1000 bytes
		got, cut := fitFieldText(text, []byte("--\r"))
		assert.True(t, cut)
		assert.Len(t, got, 65000, "65 whole posts fit in 65,535 bytes")
		assert.Equal(t, text[:65000], got)
	})

	t.Run("without a post boundary it cuts after a line ending", func(t *testing.T) {
		text := append(bytes.Repeat([]byte("a"), 100), '\r')
		text = append(text, bytes.Repeat([]byte("b"), maxFieldData)...)
		got, cut := fitFieldText(text, []byte("no such boundary"))
		assert.True(t, cut)
		assert.Len(t, got, 101)
	})

	t.Run("without any line ending it cuts at the limit", func(t *testing.T) {
		got, cut := fitFieldText(bytes.Repeat([]byte("a"), maxFieldData+1), nil)
		assert.True(t, cut)
		assert.Len(t, got, maxFieldData)
	})
}

func TestMessageBoardPostEnd(t *testing.T) {
	s := &Server{Config: Config{}}
	assert.Equal(t, "\r\r__________________________________________________________\r", string(s.messageBoardPostEnd()))

	s.Config.NewsDelimiter = "%s at %s: %s\n=====\n"
	assert.Equal(t, "\r=====\r\r", string(s.messageBoardPostEnd()))
}

// A transaction the protocol cannot carry must not cost the client its connection.
func TestClientConn_writeLoop_unencodableTransaction(t *testing.T) {
	buf := &bytes.Buffer{}
	cc := &ClientConn{
		ID:         hotline.ClientID(1),
		Connection: &nopCloserRWC{Buffer: buf},
		Logger:     NewTestLogger(),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		cc.writeLoop()
	}()

	tooLong := hotline.Field{Type: hotline.FieldData, Data: make([]byte, maxFieldData+1)}
	cc.Send(Transaction{ClientID: cc.ID, IsReply: true, ID: 7, Fields: []hotline.Field{tooLong}})
	cc.Send(Transaction{ClientID: cc.ID, Type: hotline.TranChatMsg, ID: 8, Fields: []hotline.Field{tooLong}})
	cc.Send(Transaction{ClientID: cc.ID, IsReply: true, ID: 9})
	cc.closeSendQueue()
	<-done

	r := bufio.NewReader(buf)
	first, err := hotline.ReadTransaction(r)
	require.NoError(t, err)
	assert.True(t, first.IsReply)
	assert.Equal(t, uint32(7), first.ID, "the reply that could not be sent is answered with an error")
	assert.Equal(t, uint32(1), first.ErrorCode)
	assert.Equal(t, ErrMsgReplyTooLarge, string(first.Field(hotline.FieldError).Data))

	second, err := hotline.ReadTransaction(r)
	require.NoError(t, err)
	assert.Equal(t, uint32(9), second.ID, "the unencodable notification is skipped and later sends still go out")

	_, err = hotline.ReadTransaction(r)
	assert.Error(t, err, "nothing else was written")
}
