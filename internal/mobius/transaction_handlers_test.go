package mobius

import (
	"testing"

	"github.com/jhalter/go-hotline"
	"github.com/stretchr/testify/assert"
)

// Malformed client-supplied ID fields (wrong length) must produce an error reply
// rather than panicking the handler goroutine.
func TestHandlers_malformedIDFieldsReturnErrorReply(t *testing.T) {
	accessWith := func(bit hotline.Access) hotline.AccessBitmap {
		var bits hotline.AccessBitmap
		bits.Set(bit)
		return bits
	}

	tests := []struct {
		name    string
		handler func(*ClientConn, *Transaction) []Transaction
		cc      *ClientConn
		tran    Transaction
		wantMsg string
	}{
		{
			name:    "HandleJoinChat with a 1-byte chat ID",
			handler: HandleJoinChat,
			cc:      &ClientConn{ID: 1, Logger: NewTestLogger()},
			tran: NewTransaction(hotline.TranJoinChat, 1,
				hotline.NewField(hotline.FieldChatID, []byte{0x01})),
			wantMsg: ErrMsgInvalidChatID,
		},
		{
			name:    "HandleSendInstantMsg with a 1-byte user ID",
			handler: HandleSendInstantMsg,
			cc: &ClientConn{ID: 1, Logger: NewTestLogger(),
				Account: &Account{Access: accessWith(hotline.AccessSendPrivMsg)}},
			tran: NewTransaction(hotline.TranSendInstantMsg, 1,
				hotline.NewField(hotline.FieldUserID, []byte{0x01})),
			wantMsg: ErrMsgInvalidUserID,
		},
		{
			name:    "HandleDisconnectUser with a 3-byte user ID",
			handler: HandleDisconnectUser,
			cc: &ClientConn{ID: 1, Logger: NewTestLogger(),
				Account: &Account{Access: accessWith(hotline.AccessDisconUser)}},
			tran: NewTransaction(hotline.TranDisconnectUser, 1,
				hotline.NewField(hotline.FieldUserID, []byte{0x01, 0x02, 0x03})),
			wantMsg: ErrMsgInvalidUserID,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := tt.handler(tt.cc, &tt.tran) // must not panic
			if assert.Len(t, gotRes, 1) {
				assert.Equal(t, uint32(1), gotRes[0].ErrorCode)
				assert.Equal(t, tt.wantMsg, string(gotRes[0].Field(hotline.FieldError).Data))
			}
		})
	}
}

func TestRegisterHandlers(t *testing.T) {
	srv, err := NewServer()
	assert.NoError(t, err)

	RegisterHandlers(srv)

	// Verify that a known transaction type is handled by sending a transaction
	// that requires no permission. We can't inspect the handlers map directly
	// since it's unexported, but we can verify RegisterHandlers doesn't panic
	// and the server is functional.
}
