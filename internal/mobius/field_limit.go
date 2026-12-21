package mobius

import (
	"bytes"
	"math"
)

// maxFieldData is the most data one transaction field holds: the protocol gives a field's length
// two bytes.
const maxFieldData = math.MaxUint16

// fitFieldText shortens text to fit in one transaction field, reporting whether it had to. It
// keeps the start of the text and cuts after the last occurrence of boundary that fits, so the
// text ends on a whole post or line. When boundary does not occur, it cuts after the last line
// ending, and failing that at the limit.
func fitFieldText(text, boundary []byte) ([]byte, bool) {
	if len(text) <= maxFieldData {
		return text, false
	}
	head := text[:maxFieldData]
	if len(boundary) > 0 {
		if i := bytes.LastIndex(head, boundary); i >= 0 {
			return head[:i+len(boundary)], true
		}
	}
	if i := bytes.LastIndexByte(head, '\r'); i >= 0 {
		return head[:i+1], true
	}
	return head, true
}
