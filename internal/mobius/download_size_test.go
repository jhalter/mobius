package mobius

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/jhalter/go-hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/charmap"
)

// The transfer size in a download reply counts exactly the bytes DownloadHandler then sends, and
// the flattened file object's fork count says whether a resource fork follows the data fork.
func TestDownloadTransferSizeCountsWhatIsSent(t *testing.T) {
	root := t.TempDir()
	data, rsrc := []byte("0123456789"), []byte("RSRC")
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.txt"), data, 0o644))
	require.NoError(t, os.WriteFile(rsrcPath(root, "a.txt"), rsrc, 0o644))

	var access hotline.AccessBitmap
	access.Set(hotline.AccessDownloadFile)
	cc := &ClientConn{
		ClientFileTransferMgr: NewClientFileTransferMgr(),
		Account:               &Account{Access: access},
		Logger:                slog.New(slog.DiscardHandler),
		Server: &Server{
			TextDecoder:     charmap.Macintosh.NewDecoder(),
			TextEncoder:     charmap.Macintosh.NewEncoder(),
			FS:              &OSFileStore{},
			FileTransferMgr: NewMemFileTransferMgr(),
			Config:          Config{FileRoot: root},
		},
	}

	resume := func(offset uint32) hotline.Field {
		frd := hotline.FileResumeData{Forks: []hotline.ForkInfo{{Fork: hotline.ForkTypeDATA, Offset: offset}}}
		b, err := frd.MarshalBinary()
		require.NoError(t, err)
		return hotline.NewField(hotline.FieldFileResumeData, b)
	}

	// download asks for a.txt with extra fields, then runs the transfer the reply sets up.
	download := func(t *testing.T, extra ...hotline.Field) (size uint32, sent []byte) {
		t.Helper()
		fields := append([]hotline.Field{
			hotline.NewField(hotline.FieldFileName, []byte("a.txt")),
			hotline.NewField(hotline.FieldFilePath, []byte{0, 0}),
		}, extra...)
		req := NewTransaction(hotline.TranDownloadFile, 1, fields...)
		res := HandleDownloadFile(cc, &req)
		require.Len(t, res, 1)
		require.Zero(t, res[0].ErrorCode, string(res[0].Field(hotline.FieldError).Data))
		size = binary.BigEndian.Uint32(res[0].Field(hotline.FieldTransferSize).Data)

		var refNum FileTransferID
		copy(refNum[:], res[0].Field(hotline.FieldRefNum).Data)
		ft, err := cc.Server.FileTransferMgr.Claim(refNum)
		require.NoError(t, err)
		ft.bytesSentCounter = &WriteCounter{}
		var out bytes.Buffer
		require.NoError(t, DownloadHandler(&out, filepath.Join(root, "a.txt"), ft, cc.Server.FS, cc.Logger, true))
		return size, out.Bytes()
	}

	t.Run("a download sends three forks", func(t *testing.T) {
		size, sent := download(t)
		assert.Equal(t, uint32(len(sent)), size)
		var ffo hotline.FlattenedFileObject
		n, err := ffo.ReadFrom(bytes.NewReader(sent))
		require.NoError(t, err)
		assert.Equal(t, uint16(3), ffo.ForkCount)
		rest := sent[n:]
		assert.Equal(t, data, rest[:len(data)])
		assert.Equal(t, "MACR", string(rest[len(data):len(data)+4]))
		assert.Equal(t, rsrc, rest[len(data)+16:])
	})

	t.Run("a resume sends the rest of the data fork only", func(t *testing.T) {
		size, sent := download(t, resume(4))
		assert.Equal(t, uint32(len(sent)), size)
		var ffo hotline.FlattenedFileObject
		n, err := ffo.ReadFrom(bytes.NewReader(sent))
		require.NoError(t, err)
		assert.Equal(t, uint16(2), ffo.ForkCount)
		assert.Equal(t, uint32(6), ffo.FlatFileDataForkHeader.DataSize)
		assert.Equal(t, data[4:], sent[n:])
	})

	t.Run("a preview sends the data fork only", func(t *testing.T) {
		size, sent := download(t, hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 2}))
		assert.Equal(t, uint32(len(sent)), size)
		assert.Equal(t, data, sent)
	})

	t.Run("a resume past the end of the file is refused", func(t *testing.T) {
		req := NewTransaction(hotline.TranDownloadFile, 1,
			hotline.NewField(hotline.FieldFileName, []byte("a.txt")),
			hotline.NewField(hotline.FieldFilePath, []byte{0, 0}),
			resume(11),
		)
		res := HandleDownloadFile(cc, &req)
		require.Len(t, res, 1)
		assert.NotZero(t, res[0].ErrorCode)
		assert.Equal(t, ErrMsgFileResumeData, string(res[0].Field(hotline.FieldError).Data))
	})
}
