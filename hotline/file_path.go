package hotline

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"runtime"
	"strings"

	"golang.org/x/text/encoding"
)

// FilePathItem represents the file or directory portion of a delimited file path (e.g. foo and bar in "/foo/bar")
// Example bytes:
// 00 00
// 09
// 73 75 62 66 6f 6c 64 65 72  "subfolder"
type FilePathItem struct {
	Len  byte
	Name []byte
}

const fileItemMinLen = 3

// fileItemScanner implements bufio.SplitFunc for parsing incoming byte slices into complete tokens
func fileItemScanner(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if len(data) < fileItemMinLen {
		if atEOF && len(data) > 0 {
			return 0, nil, io.ErrUnexpectedEOF
		}
		return 0, nil, nil
	}

	advance = fileItemMinLen + int(data[2])
	if len(data) < advance {
		if atEOF {
			return 0, nil, io.ErrUnexpectedEOF
		}
		return 0, nil, nil
	}
	return advance, data[0:advance], nil
}

// Write implements the io.Writer interface for FilePathItem
func (fpi *FilePathItem) Write(b []byte) (n int, err error) {
	if len(b) < 3 {
		return n, errors.New("buflen too small")
	}
	end := fileItemMinLen + int(b[2])
	if len(b) < end {
		return 0, io.ErrUnexpectedEOF
	}
	fpi.Len = b[2]
	fpi.Name = b[fileItemMinLen:end]

	return int(fpi.Len) + fileItemMinLen, nil
}

type FilePath struct {
	ItemCount [2]byte
	Items     []FilePathItem
}

// Write implements io.Writer interface for FilePath
func (fp *FilePath) Write(b []byte) (n int, err error) {
	reader := bytes.NewReader(b)
	err = binary.Read(reader, binary.BigEndian, &fp.ItemCount)
	if err != nil && !errors.Is(err, io.EOF) {
		return n, err
	}
	if errors.Is(err, io.EOF) {
		return n, nil
	}

	scanner := bufio.NewScanner(reader)
	scanner.Split(fileItemScanner)

	for i := 0; i < int(binary.BigEndian.Uint16(fp.ItemCount[:])); i++ {
		var fpi FilePathItem
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return n, err
			}
			return n, io.ErrUnexpectedEOF
		}

		// Make a new []byte slice and copy the scanner bytes to it.  This is critical to avoid a data race as the
		// scanner re-uses the buffer for subsequent scans.
		buf := make([]byte, len(scanner.Bytes()))
		copy(buf, scanner.Bytes())

		if _, err := fpi.Write(buf); err != nil {
			return n, err
		}
		fp.Items = append(fp.Items, fpi)
	}

	return n, nil
}

// IsDropbox checks if a FilePath matches the special drop box folder type
func (fp *FilePath) IsDropbox() bool {
	if fp.Len() == 0 {
		return false
	}

	return isDropBox(string(fp.Items[fp.Len()-1].Name))
}

func (fp *FilePath) IsUploadDir() bool {
	if fp.Len() == 0 {
		return false
	}

	return strings.Contains(strings.ToLower(string(fp.Items[fp.Len()-1].Name)), "upload")
}

func (fp *FilePath) Len() uint16 {
	return binary.BigEndian.Uint16(fp.ItemCount[:])
}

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
	var fp FilePath
	if filePath != nil {
		if _, err = fp.Write(filePath); err != nil {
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
