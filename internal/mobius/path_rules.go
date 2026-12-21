package mobius

import (
	"errors"
	"fmt"
	"path"
	"runtime"
	"strings"

	"github.com/jhalter/go-hotline"
	"golang.org/x/text/encoding"
)

// ErrInvalidPath indicates a client file name or path item that does not name exactly one
// entry inside its parent folder.
var ErrInvalidPath = errors.New("invalid file path")

// ValidPathComponent reports whether name, decoded from a client request, names exactly one
// entry inside its parent folder on this platform. Names are rejected rather than cleaned:
// cleaning "upload/.." or `..\x` yields a different folder from the one the client named,
// which permission checks on the raw item would not see.
func ValidPathComponent(name string) bool {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return false
	}
	// On Windows a colon names a drive or an alternate data stream.
	return runtime.GOOS != "windows" || !strings.Contains(name, ":")
}

// ReadPath returns the path of fileName within filePath under fileRoot. Every path item and a
// non-empty fileName must each be a single path component; an empty fileName refers to the
// folder named by filePath.
func ReadPath(fileRoot string, filePath, fileName []byte, decoder *encoding.Decoder) (fullPath string, err error) {
	var fp hotline.FilePath
	if filePath != nil {
		if err = fp.UnmarshalBinary(filePath); err != nil {
			return "", err
		}
	}

	// Decode only client-provided path components using the configured text encoding.
	// The fileRoot is already a UTF-8 filesystem path and must not be decoded.
	var subPath string
	for _, pathItem := range fp.Items {
		name, err := decoder.String(string(pathItem.Name))
		if err != nil {
			return "", fmt.Errorf("invalid filepath encoding: %w", err)
		}
		if !ValidPathComponent(name) {
			return "", fmt.Errorf("%w: path item %q", ErrInvalidPath, name)
		}
		subPath = path.Join(subPath, name)
	}

	decodedFileName, err := decoder.String(string(fileName))
	if err != nil {
		return "", fmt.Errorf("invalid filename encoding: %w", err)
	}
	if decodedFileName != "" && !ValidPathComponent(decodedFileName) {
		return "", fmt.Errorf("%w: file name %q", ErrInvalidPath, decodedFileName)
	}

	return path.Join(fileRoot, subPath, decodedFileName), nil
}

// ReadItemPath is ReadPath for a request that acts on one named file or folder. The name is
// required, so such a request can never act on the file root itself, or on the sibling
// files (".info_", ".rsrc_", ".incomplete") that would then sit outside it.
func ReadItemPath(fileRoot string, filePath, fileName []byte, decoder *encoding.Decoder) (string, error) {
	if len(fileName) == 0 {
		return "", fmt.Errorf("%w: missing file name", ErrInvalidPath)
	}
	return ReadPath(fileRoot, filePath, fileName, decoder)
}

// IsUploadDir reports whether the last item of fp names an upload folder: one with "upload" in
// its name, in any case.
func IsUploadDir(fp *hotline.FilePath) bool {
	if fp.Len() == 0 {
		return false
	}
	return strings.Contains(strings.ToLower(string(fp.Items[fp.Len()-1].Name)), "upload")
}
