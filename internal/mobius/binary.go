package mobius

import (
	"encoding"
	"encoding/binary"
	"io"
)

// writeBinary encodes m and writes it to w.
func writeBinary(w io.Writer, m encoding.BinaryMarshaler) error {
	b, err := m.MarshalBinary()
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// beNum returns v as the original servers write a number in a field: in two bytes when it fits
// in them, otherwise in four.
func beNum(v uint32) []byte {
	if v <= 0xFFFF {
		return binary.BigEndian.AppendUint16(nil, uint16(v))
	}
	return be32(v)
}

// be32 returns v as four big-endian bytes, the form of the protocol's 32-bit fields.
func be32(v uint32) []byte {
	return binary.BigEndian.AppendUint32(nil, v)
}
