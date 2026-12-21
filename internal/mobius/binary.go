package mobius

import (
	"encoding"
	"io"
)

// writeBinary encodes m and writes it to w, returning the bytes written. Its results match
// io.Copy's, which it replaces for protocol values.
func writeBinary(w io.Writer, m encoding.BinaryMarshaler) (int64, error) {
	b, err := m.MarshalBinary()
	if err != nil {
		return 0, err
	}
	n, err := w.Write(b)
	return int64(n), err
}
