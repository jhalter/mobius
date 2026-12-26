package mobius

import (
	"encoding/binary"
	"math/rand"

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

// wire returns the transaction as it is sent to its client.
func (t *Transaction) wire() hotline.Transaction {
	return hotline.Transaction{
		Type:      t.Type,
		ID:        t.ID,
		IsReply:   t.IsReply,
		ErrorCode: t.ErrorCode,
		Fields:    t.Fields,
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
	return nil
}

// Field returns the first field of type id, or an empty field if the transaction has none.
func (t *Transaction) Field(id hotline.FieldType) *hotline.Field {
	w := t.wire()
	return w.Field(id)
}

// findField returns the first field of type id in fields, or nil if there is none.
func findField(id hotline.FieldType, fields []hotline.Field) *hotline.Field {
	for i := range fields {
		if fields[i].Type == id {
			return &fields[i]
		}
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
