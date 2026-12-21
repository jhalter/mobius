package mobius

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/jhalter/go-hotline"
)

type transfer struct {
	Protocol        [4]byte // "HTXF" 0x48545846
	ReferenceNumber [4]byte // Unique Type generated for the transfer
	DataSize        [4]byte // File size
	RSVD            [4]byte // Not implemented in Hotline Protocol
}

func (tf *transfer) Write(b []byte) (int, error) {
	if err := binary.Read(bytes.NewReader(b), binary.BigEndian, tf); err != nil {
		return 0, err
	}

	if string(tf.Protocol[:]) != hotline.HTXF {
		return 0, errors.New("invalid protocol")
	}

	return len(b), nil
}
