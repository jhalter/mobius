package mobius

import (
	"strings"

	"golang.org/x/text/encoding"
	"golang.org/x/text/unicode/norm"
)

// encodeName encodes the name on disk of a file or folder for clients. macOS can store an accented
// letter as the letter and a separate accent, which Mac Roman lacks, so a name that has no encoding
// as it is gets one from its composed form.
func encodeName(encoder *encoding.Encoder, name string) (string, error) {
	name = toClientName(name)
	encoded, err := encoder.String(name)
	if err != nil {
		return encoder.String(norm.NFC.String(name))
	}
	return encoded, nil
}

// encodeNameLossy is encodeName for a name that the client never sends back. Characters that have
// no encoding become underscores, which every client can use in the name of a file.
func encodeNameLossy(encoder *encoding.Encoder, name string) string {
	if encoded, err := encodeName(encoder, name); err == nil {
		return encoded
	}
	var b strings.Builder
	for _, r := range norm.NFC.String(toClientName(name)) {
		encoded, err := encoder.String(string(r))
		if err != nil {
			encoded = "_"
		}
		b.WriteString(encoded)
	}
	return b.String()
}
