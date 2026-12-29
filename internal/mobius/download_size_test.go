package mobius

import (
	"bytes"
	"encoding/binary"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/jhalter/hotline"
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
			FS:              tempStore(),
			FileTransferMgr: NewMemFileTransferMgr(),
			Config:          Config{FileRoot: root},
		},
	}

	resume := func(forks ...hotline.ForkOffset) hotline.Field {
		frd := hotline.FileResumeData{Forks: forks}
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
		size = fieldNumber(res[0].Field(hotline.FieldTransferSize).Data)

		var refNum FileTransferID
		copy(refNum[:], res[0].Field(hotline.FieldRefNum).Data)
		ft, err := cc.Server.FileTransferMgr.Claim(refNum)
		require.NoError(t, err)
		ft.bytesSentCounter = &WriteCounter{}
		var out bytes.Buffer
		require.NoError(t, DownloadHandler(&out, filepath.Join(root, "a.txt"), ft, cc.Server.FS, cc.Logger, true))
		return size, out.Bytes()
	}

	data4 := hotline.ForkOffset{Fork: hotline.ForkTypeDATA, Offset: 4}
	dataDone := hotline.ForkOffset{Fork: hotline.ForkTypeDATA, Offset: 10}
	rsrc2 := hotline.ForkOffset{Fork: hotline.ForkTypeMACR, Offset: 2}
	rsrcDone := hotline.ForkOffset{Fork: hotline.ForkTypeMACR, Offset: 4}
	for _, tc := range []struct {
		name               string
		forks              []hotline.ForkOffset
		wantData, wantRsrc []byte
	}{
		{"fresh download", nil, data, rsrc},
		{"data only offset", []hotline.ForkOffset{data4}, data[4:], rsrc},
		{"resource only offset", []hotline.ForkOffset{rsrc2}, data, rsrc[2:]},
		{"resource first", []hotline.ForkOffset{rsrc2, data4}, data[4:], rsrc[2:]},
		{"data complete", []hotline.ForkOffset{dataDone, rsrc2}, data[10:], rsrc[2:]},
		{"both complete", []hotline.ForkOffset{dataDone, rsrcDone}, data[10:], rsrc[4:]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fields []hotline.Field
			if tc.forks != nil {
				fields = append(fields, resume(tc.forks...))
			}
			size, sent := download(t, fields...)
			checkDownloadForks(t, size, sent, tc.wantData, tc.wantRsrc)
		})
	}

	t.Run("a preview sends the data fork only", func(t *testing.T) {
		size, sent := download(t, hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 2}))
		assert.Equal(t, uint32(len(sent)), size)
		assert.Equal(t, data, sent)
	})

	// As on the original servers, a preview is sent whole whatever the resume data says.
	t.Run("a preview ignores resume data", func(t *testing.T) {
		size, sent := download(t, resume(rsrc2, data4), hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 2}))
		assert.Equal(t, uint32(len(sent)), size)
		assert.Equal(t, data, sent)
	})

	// As on the original servers, a client that says it has more of a fork than there is gets
	// none of that fork, and the rest of the file.
	t.Run("offset past end of DATA", func(t *testing.T) {
		size, sent := download(t, resume(hotline.ForkOffset{Fork: hotline.ForkTypeDATA, Offset: 9000}))
		checkDownloadForks(t, size, sent, []byte{}, rsrc)
	})
	t.Run("offset past end of MACR", func(t *testing.T) {
		size, sent := download(t, resume(hotline.ForkOffset{Fork: hotline.ForkTypeMACR, Offset: 9000}))
		checkDownloadForks(t, size, sent, data, []byte{})
	})
}

// Hotline Server 1.9.1 sends a MACR header even when no resource bytes remain.
func checkDownloadForks(t *testing.T, size uint32, sent, data, rsrc []byte) {
	t.Helper()
	require.Equal(t, uint32(len(sent)), size)
	var ffo hotline.FlattenedFileObject
	n, err := ffo.ReadFrom(bytes.NewReader(sent))
	require.NoError(t, err)
	require.Equal(t, uint16(3), ffo.ForkCount)
	assert.Equal(t, hotline.ForkTypeDATA, ffo.DataHeader.ForkType)
	assert.Equal(t, uint32(len(data)), ffo.DataHeader.DataSize)
	rest := sent[n:]
	require.Len(t, rest, len(data)+16+len(rsrc))
	assert.Equal(t, data, rest[:len(data)])
	var header hotline.ForkHeader
	require.NoError(t, header.UnmarshalBinary(rest[len(data):len(data)+16]))
	assert.Equal(t, hotline.ForkTypeMACR, header.ForkType)
	assert.Equal(t, uint32(len(rsrc)), header.DataSize)
	assert.Equal(t, rsrc, rest[len(data)+16:])
}

// bigRsrcStore reports the resource fork at rsrc as 4 GiB and 7 bytes.
type bigRsrcStore struct {
	FileStore
	rsrc string
}

type sizedInfo struct {
	fs.FileInfo
	size int64
}

func (i sizedInfo) Size() int64 { return i.size }

func (s bigRsrcStore) Stat(name string) (fs.FileInfo, error) {
	info, err := s.FileStore.Stat(name)
	if err == nil && name == s.rsrc {
		return sizedInfo{info, 1<<32 + 7}, nil
	}
	return info, err
}

// ReadDir describes the resource fork as Stat does.
func (s bigRsrcStore) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := s.FileStore.ReadDir(name)
	for i, entry := range entries {
		if filepath.Join(name, entry.Name()) == s.rsrc {
			entries[i] = sizedEntry{entry, 1<<32 + 7}
		}
	}
	return entries, err
}

type sizedEntry struct {
	fs.DirEntry
	size int64
}

func (e sizedEntry) Info() (fs.FileInfo, error) {
	info, err := e.DirEntry.Info()
	return sizedInfo{info, e.size}, err
}

// A resource fork too large for its 32-bit size is refused, not announced with its size wrapped.
func TestDownloadRefusesAResourceForkOver4GiB(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.txt"), []byte("data"), 0o644))
	require.NoError(t, os.WriteFile(rsrcPath(root, "a.txt"), []byte("rsrc"), 0o644))
	store := bigRsrcStore{FileStore: tempStore(), rsrc: rsrcPath(root, "a.txt")}

	var access hotline.AccessBitmap
	access.Set(hotline.AccessDownloadFile)
	cc := &ClientConn{
		ClientFileTransferMgr: NewClientFileTransferMgr(),
		Account:               &Account{Access: access},
		Logger:                slog.New(slog.DiscardHandler),
		Server: &Server{
			TextDecoder:     charmap.Macintosh.NewDecoder(),
			TextEncoder:     charmap.Macintosh.NewEncoder(),
			FS:              store,
			FileTransferMgr: NewMemFileTransferMgr(),
			Config:          Config{FileRoot: root},
		},
	}
	req := NewTransaction(hotline.TranDownloadFile, 1,
		hotline.NewField(hotline.FieldFileName, []byte("a.txt")),
		hotline.NewField(hotline.FieldFilePath, []byte{0, 0}),
	)
	res := HandleDownloadFile(cc, &req)
	require.Len(t, res, 1)
	assert.NotZero(t, res[0].ErrorCode)
	assert.Equal(t, ErrMsgDownloadFile, string(res[0].Field(hotline.FieldError).Data))

	resume, err := (hotline.FileResumeData{Forks: []hotline.ForkOffset{{Fork: hotline.ForkTypeDATA, Offset: 2}}}).MarshalBinary()
	require.NoError(t, err)
	req.Fields = append(req.Fields, hotline.NewField(hotline.FieldFileResumeData, resume))
	res = HandleDownloadFile(cc, &req)
	require.Len(t, res, 1)
	assert.NotZero(t, res[0].ErrorCode)
	assert.Equal(t, ErrMsgDownloadFile, string(res[0].Field(hotline.FieldError).Data))

	// Classic peers cannot fetch this file. Only a negotiated listing includes it.
	fields, err := GetFileNameList(store, root, []string{`^\.`}, // the default, which hides the fork sidecars
		charmap.Macintosh.NewEncoder(), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.Empty(t, fields)
	fields, err = getFileNameList(true, store, root, []string{`^\.`}, charmap.Macintosh.NewEncoder(), NewTestLogger())
	require.NoError(t, err)
	require.Len(t, fields, 2)
	assert.Equal(t, hotline.FieldFileSize64, fields[1].Type)
	assert.Greater(t, binary.BigEndian.Uint64(fields[1].Data), uint64(math.MaxUint32))
	var fnwi hotline.FileNameWithInfo
	require.NoError(t, fnwi.UnmarshalBinary(fields[0].Data))
	assert.Equal(t, uint32(math.MaxUint32), fnwi.Size)
}

// A data fork too large to send leaves its folder listable: the file is left out of the list,
// and its neighbours are listed.
func TestFileListSkipsADataForkOf4GiB(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "small.txt"), []byte("hi"), 0o644))
	for name, size := range map[string]int64{"max.img": math.MaxUint32, "four.img": 1 << 32} {
		f, err := os.Create(filepath.Join(root, name))
		require.NoError(t, err)
		require.NoError(t, f.Truncate(size)) // sparse: no disk space used
		require.NoError(t, f.Close())
	}

	fields, err := GetFileNameList(tempStore(), root, nil, charmap.Macintosh.NewEncoder(), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	var names []string
	for _, field := range fields {
		var fnwi hotline.FileNameWithInfo
		require.NoError(t, fnwi.UnmarshalBinary(field.Data))
		names = append(names, string(fnwi.Name))
	}
	assert.ElementsMatch(t, []string{"small.txt", "max.img"}, names, "a file of 2^32 bytes is left out; one byte less is listed")
}

// A file that changes between the download's request and its transfer, as it can while the
// download waits in the queue, is not sent with a size other than the one announced.
func TestDownloadStopsWhenTheFileChangedSinceTheRequest(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "a.txt")
	require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))

	var access hotline.AccessBitmap
	access.Set(hotline.AccessDownloadFile)
	cc := &ClientConn{
		ClientFileTransferMgr: NewClientFileTransferMgr(),
		Account:               &Account{Access: access},
		Logger:                slog.New(slog.DiscardHandler),
		Server: &Server{
			TextDecoder:     charmap.Macintosh.NewDecoder(),
			TextEncoder:     charmap.Macintosh.NewEncoder(),
			FS:              tempStore(),
			FileTransferMgr: NewMemFileTransferMgr(),
			Config:          Config{FileRoot: root},
		},
	}
	req := NewTransaction(hotline.TranDownloadFile, 1,
		hotline.NewField(hotline.FieldFileName, []byte("a.txt")),
		hotline.NewField(hotline.FieldFilePath, []byte{0, 0}),
	)
	res := HandleDownloadFile(cc, &req)
	require.Len(t, res, 1)
	require.Zero(t, res[0].ErrorCode)
	var refNum FileTransferID
	copy(refNum[:], res[0].Field(hotline.FieldRefNum).Data)
	ft, err := cc.Server.FileTransferMgr.Claim(refNum)
	require.NoError(t, err)
	ft.bytesSentCounter = &WriteCounter{}

	require.NoError(t, os.WriteFile(path, []byte("after, and longer"), 0o644))
	var out bytes.Buffer
	err = DownloadHandler(&out, path, ft, cc.Server.FS, cc.Logger, true)
	require.ErrorIs(t, err, ErrFileChanged)
	assert.Zero(t, out.Len(), "nothing is sent")
}

// A preview announces its data fork alone, so a change to the data fork stops it even when the
// whole file keeps its size.
func TestQueuedPreviewStopsWhenItsDataForkChanged(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "a.txt")
	require.NoError(t, os.WriteFile(path, []byte("123456"), 0o644))
	require.NoError(t, os.WriteFile(rsrcPath(root, "a.txt"), []byte("RSRC"), 0o644))

	var access hotline.AccessBitmap
	access.Set(hotline.AccessDownloadFile)
	cc := &ClientConn{
		ClientFileTransferMgr: NewClientFileTransferMgr(),
		Account:               &Account{Access: access},
		Logger:                slog.New(slog.DiscardHandler),
		Server: &Server{
			TextDecoder:     charmap.Macintosh.NewDecoder(),
			TextEncoder:     charmap.Macintosh.NewEncoder(),
			FS:              tempStore(),
			FileTransferMgr: NewMemFileTransferMgr(),
			Config:          Config{FileRoot: root},
		},
	}
	req := NewTransaction(hotline.TranDownloadFile, 1,
		hotline.NewField(hotline.FieldFileName, []byte("a.txt")),
		hotline.NewField(hotline.FieldFilePath, []byte{0, 0}),
		hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 2}),
	)
	res := HandleDownloadFile(cc, &req)
	require.Len(t, res, 1)
	require.Zero(t, res[0].ErrorCode)
	assert.Equal(t, uint32(6), fieldNumber(res[0].Field(hotline.FieldTransferSize).Data))
	var refNum FileTransferID
	copy(refNum[:], res[0].Field(hotline.FieldRefNum).Data)
	ft, err := cc.Server.FileTransferMgr.Claim(refNum)
	require.NoError(t, err)
	ft.bytesSentCounter = &WriteCounter{}

	// The data fork grows by as much as the resource fork shrinks.
	require.NoError(t, os.WriteFile(path, []byte("12345678"), 0o644))
	require.NoError(t, os.WriteFile(rsrcPath(root, "a.txt"), []byte("RS"), 0o644))
	var out bytes.Buffer
	err = DownloadHandler(&out, path, ft, cc.Server.FS, cc.Logger, true)
	require.ErrorIs(t, err, ErrFileChanged)
	assert.Zero(t, out.Len(), "nothing is sent")
}
