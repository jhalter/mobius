package mobius

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand"
	"slices"

	"github.com/jhalter/hotline"
)

// Transaction is a Hotline transaction with the client it belongs to: the sender of a request,
// or the client a reply or notification is routed to.
type Transaction struct {
	ClientID hotline.ClientID

	Type      hotline.TranType
	ID        uint32
	IsReply   bool
	ErrorCode uint32
	Fields    []hotline.Field

	// last marks the last transaction its client is to be sent: the session ends as soon as it
	// has been written.
	last bool
}

// NewTransaction returns a transaction of type t for the client clientID, with a random ID.
func NewTransaction(t hotline.TranType, clientID hotline.ClientID, fields ...hotline.Field) Transaction {
	return Transaction{
		ClientID: clientID,
		Type:     t,
		ID:       rand.Uint32(),
		Fields:   fields,
	}
}

// noticeOrder is the order in which Hotline Server 1.9.1 writes the fields of what it sends
// unasked. No client is known to depend on it; it is kept so that the server looks the same on
// the wire. A transaction with any other field is written as its handler listed it: 1.9.1 has
// no one order for those, nor for 106 ChatMsg.
var noticeOrder = map[hotline.TranType][]hotline.FieldType{
	hotline.TranServerMsg:            {hotline.FieldUserID, hotline.FieldUserName, hotline.FieldOptions, hotline.FieldData, hotline.FieldQuotingMsg},
	hotline.TranUserBroadcast:        {hotline.FieldUserID, hotline.FieldUserName, hotline.FieldData},
	hotline.TranInviteToChat:         {hotline.FieldChatID, hotline.FieldUserID, hotline.FieldUserName},
	hotline.TranNotifyChatChangeUser: {hotline.FieldChatID, hotline.FieldUserID, hotline.FieldUserIconID, hotline.FieldUserFlags, hotline.FieldUserName},
	hotline.TranNotifyChangeUser:     {hotline.FieldUserID, hotline.FieldUserIconID, hotline.FieldUserFlags, hotline.FieldUserName},
}

// wire returns the transaction as it is sent to its client.
func (t *Transaction) wire() hotline.Transaction {
	fields := t.Fields
	if order, ok := noticeOrder[t.Type]; ok && !t.IsReply {
		rank := func(f hotline.Field) int { return slices.Index(order, f.Type) }
		if !slices.ContainsFunc(fields, func(f hotline.Field) bool { return rank(f) < 0 }) {
			fields = slices.Clone(fields)
			slices.SortStableFunc(fields, func(a, b hotline.Field) int { return rank(a) - rank(b) })
		}
	}
	return hotline.Transaction{
		Type:      t.Type,
		ID:        t.ID,
		IsReply:   t.IsReply,
		ErrorCode: t.ErrorCode,
		Fields:    fields,
	}
}

// MarshalBinary encodes the transaction in its wire form, which does not include ClientID.
func (t Transaction) MarshalBinary() ([]byte, error) {
	return t.wire().MarshalBinary()
}

// UnmarshalBinary decodes a transaction from its wire form, leaving ClientID as it is.
func (t *Transaction) UnmarshalBinary(b []byte) error {
	var w hotline.Transaction
	if err := w.UnmarshalBinary(b); err != nil {
		return err
	}
	t.Type, t.ID, t.IsReply, t.ErrorCode, t.Fields = w.Type, w.ID, w.IsReply, w.ErrorCode, w.Fields
	// Any flag but 0 marks a reply, as on Hotline Server 1.9.1.
	t.IsReply = b[1] != 0
	return nil
}

// Field returns the field of type id, or an empty field if the transaction has none. When the
// type comes more than once the last one counts, as on Hotline Server 1.9.1.
func (t *Transaction) Field(id hotline.FieldType) *hotline.Field {
	if f := findField(id, t.Fields); f != nil {
		c := *f
		return &c
	}
	return &hotline.Field{}
}

// findField returns the last field of type id in fields, or nil if there is none.
func findField(id hotline.FieldType, fields []hotline.Field) *hotline.Field {
	for i := len(fields) - 1; i >= 0; i-- {
		if fields[i].Type == id {
			return &fields[i]
		}
	}
	return nil
}

// requestScanner splits a client's stream into transactions as hotline.TransactionScanner does,
// and gives up with bufio.ErrTooLong as soon as a header announces a transaction larger than
// maxRequestSize, without waiting for its body: Hotline Server 1.9.1 hangs up at that point too.
func requestScanner(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if len(data) >= 16 && int64(binary.BigEndian.Uint32(data[12:16]))+20 > maxRequestSize {
		return 0, nil, bufio.ErrTooLong
	}
	return hotline.TransactionScanner(data, atEOF)
}

// acceptHandshake reads a client's handshake and answers it as Hotline Server 1.9.1 does. One
// for another protocol than TRTP gets no answer. One for TRTP that names another sub-protocol
// than HOTL, a version other than 1 or a sub-version below 2 is answered with error code 1.
// Both return hotline.ErrInvalidHandshake, and the connection is to be closed.
func acceptHandshake(rw io.ReadWriter) error {
	var h [12]byte
	if _, err := io.ReadFull(rw, h[:]); err != nil {
		return fmt.Errorf("read handshake: %w", err)
	}
	if string(h[:4]) != "TRTP" {
		return hotline.ErrInvalidHandshake
	}
	answer := []byte{'T', 'R', 'T', 'P', 0, 0, 0, 0}
	ok := string(h[4:8]) == "HOTL" && binary.BigEndian.Uint16(h[8:10]) == 1 && binary.BigEndian.Uint16(h[10:12]) >= 2
	if !ok {
		answer[7] = 1
	}
	if _, err := rw.Write(answer); err != nil {
		return fmt.Errorf("send handshake response: %w", err)
	}
	if !ok {
		return hotline.ErrInvalidHandshake
	}
	return nil
}

// userListInt returns a client-supplied icon or flags value as the 16 bits a user list entry
// holds. Clients send these as 2 or 4 bytes; anything else counts as 0.
func userListInt(b []byte) uint16 {
	switch len(b) {
	case 2:
		return binary.BigEndian.Uint16(b)
	case 4:
		return binary.BigEndian.Uint16(b[2:])
	}
	return 0
}
