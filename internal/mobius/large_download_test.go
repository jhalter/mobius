package mobius

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/require"
)

// A sparse file lets the test exercise both sides of the 32-bit boundary
// while sending only the header and a resumed tail over TCP.
func TestLargeDownload(t *testing.T) {
	s := startE2EServer(t)
	const name = "large.img"
	const offset = 1<<32 + 7
	const size = offset + 4
	f, err := os.Create(filepath.Join(s.cfgDir, "Files", name))
	require.NoError(t, err)
	_, err = f.WriteAt([]byte("tail"), offset)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	c, err := hotline.Dial(t.Context(), s.addr, hotline.Config{Username: "wide", IconID: e2eIcon, Login: e2eAdminLogin, Password: e2eAdminPass, Capabilities: hotline.LargeFiles | 1<<40})
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	go func() { _ = c.Serve(t.Context()) }()
	wide := &e2eClient{client: c, t: t}
	classic := connectE2E(t, s.addr, "guest", "")
	require.Equal(t, []byte{0, 1}, c.LoginReply().Field(hotline.FieldCapabilities).Data)
	require.Nil(t, classic.client.LoginReply().Field(hotline.FieldCapabilities).Data)
	file := hotline.NewField(hotline.FieldFileName, []byte(name))
	for _, client := range []*e2eClient{wide, classic} {
		list := client.roundTrip(newReq(hotline.TranGetFileNameList))
		require.Zero(t, list.ErrorCode)
		found := false
		for i, field := range list.Fields {
			if client == classic {
				require.NotEqual(t, hotline.FieldFileSize64, field.Type)
			}
			if field.Type != hotline.FieldFileNameWithInfo {
				continue
			}
			var entry hotline.FileNameWithInfo
			require.NoError(t, entry.UnmarshalBinary(field.Data))
			if string(entry.Name) == name {
				found = true
				require.Equal(t, uint32(math.MaxUint32), entry.Size)
				require.Greater(t, len(list.Fields), i+1)
				require.Equal(t, hotline.NewSizeField(hotline.FieldFileSize64, size), list.Fields[i+1])
			}
		}
		require.Equal(t, client == wide, found)
	}
	require.True(t, isError(classic.roundTrip(newReq(hotline.TranDownloadFile, file))))
	info := wide.roundTrip(newReq(hotline.TranGetFileInfo, file))
	require.Equal(t, hotline.NewSizeField(hotline.FieldFileSize64, size), *info.Field(hotline.FieldFileSize64))
	require.Equal(t, be32(math.MaxUint32), info.Field(hotline.FieldFileSize).Data)

	open := func(reply hotline.Transaction) net.Conn {
		t.Helper()
		require.Zero(t, reply.ErrorCode)
		require.Equal(t, hotline.NewSizeField(hotline.FieldFileSize64, size), *reply.Field(hotline.FieldFileSize64))
		n := binary.BigEndian.Uint64(reply.Field(hotline.FieldTransferSize64).Data)
		conn, err := net.DialTimeout("tcp", s.xferAddr, 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		_, err = conn.Write(hotline.LargeDownloadHeader([4]byte(reply.Field(hotline.FieldRefNum).Data), n))
		require.NoError(t, err)
		return conn
	}
	full := wide.roundTrip(newReq(hotline.TranDownloadFile, file))
	conn := open(full)
	var ffo hotline.FlattenedFileObject
	n, err := ffo.ReadFrom(conn)
	require.NoError(t, err)
	require.Equal(t, uint64(size), ffo.DataHeader.LargeSize())
	require.Equal(t, be32(math.MaxUint32), full.Field(hotline.FieldTransferSize).Data)
	require.Equal(t, uint64(n+size+16), binary.BigEndian.Uint64(full.Field(hotline.FieldTransferSize64).Data))
	require.NoError(t, conn.Close())

	rflt, err := (hotline.FileResumeData{Forks: []hotline.ForkOffset{{Fork: hotline.ForkTypeDATA, Offset: math.MaxUint32}}}).MarshalBinary()
	require.NoError(t, err)
	resume := hotline.NewField(hotline.FieldFileResumeData, rflt)
	off := hotline.NewSizeField(hotline.FieldOffset64, offset)
	reply := wide.roundTrip(newReq(hotline.TranDownloadFile, file, resume, off))
	conn = open(reply)
	require.Equal(t, off, *reply.Field(hotline.FieldOffset64))
	n, err = ffo.ReadFrom(conn)
	require.NoError(t, err)
	require.Equal(t, uint64(4), ffo.DataHeader.LargeSize())
	require.Equal(t, uint64(n+4+16), binary.BigEndian.Uint64(reply.Field(hotline.FieldTransferSize64).Data))
	tail := make([]byte, 20)
	_, err = io.ReadFull(conn, tail)
	require.NoError(t, err)
	require.Equal(t, "tailMACR", string(tail[:8]))
	require.NoError(t, conn.Close())

	preview := wide.roundTrip(newReq(hotline.TranDownloadFile, file, resume, off, hotline.NewField(hotline.FieldFileTransferOptions, []byte{2})))
	conn = open(preview)
	require.Equal(t, uint64(4), binary.BigEndian.Uint64(preview.Field(hotline.FieldTransferSize64).Data))
	_, err = io.ReadFull(conn, tail[:4])
	require.NoError(t, err)
	require.Equal(t, "tail", string(tail[:4]))
	require.NoError(t, conn.Close())
}

func TestLargeFolderVisibility(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Folder")
	require.NoError(t, os.Mkdir(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "small"), []byte("123"), 0644))
	file, err := os.Create(filepath.Join(dir, "big"))
	require.NoError(t, err)
	require.NoError(t, file.Truncate(1<<32))
	require.NoError(t, file.Close())
	store := NewOSFileStore(root)
	for _, large := range []bool{false, true} {
		size, count, err := folderTotals(store, dir, large)
		require.NoError(t, err)
		children, err := listedItemCount(store, dir, nil, large)
		require.NoError(t, err)
		require.Equal(t, count, children)
		if large {
			require.Equal(t, uint64(2), count)
			require.Equal(t, uint64(1<<32+3), size)
		} else {
			require.Equal(t, uint64(1), count)
			require.Equal(t, uint64(3), size)
		}
	}
}

// Changing only the high word while a preview is queued must invalidate
// its reference before the first byte of the replacement file is sent.
func TestLargeQueuedPreviewChanged(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "preview.txt")
	require.NoError(t, os.WriteFile(path, []byte("new"), 0644))
	ft := &FileTransfer{
		FileRoot: root, Type: FileDownload, largeFiles: true, Options: []byte{0, 2},
		TransferSize: transferLength(1<<32 + 3), bytesSentCounter: &WriteCounter{},
	}
	var out bytes.Buffer
	err := DownloadHandler(&out, path, ft, NewOSFileStore(root), NewTestLogger(), true)
	require.ErrorIs(t, err, ErrFileChanged)
	require.Empty(t, out.Bytes())
}

func TestDownloadExtensionValidation(t *testing.T) {
	ft := FileTransfer{Type: FileDownload, TransferSize: transferLength(1 << 32)}
	extra := bytes.NewReader(binary.BigEndian.AppendUint64(nil, 1<<32))
	require.Error(t, ft.readExtensions(extra, 3, 0))
	require.Equal(t, 8, extra.Len())
	ft.largeFiles = true
	for _, flags := range []uint32{0, 2, 5, 9, 17} {
		require.Error(t, ft.readExtensions(extra, flags, 0))
		require.Equal(t, 8, extra.Len())
	}
	require.Error(t, ft.readExtensions(extra, 1, 7))
	require.Equal(t, 8, extra.Len())
	require.Error(t, ft.readExtensions(bytes.NewReader(binary.BigEndian.AppendUint64(nil, 1<<32+1)), 3, 0))
	require.NoError(t, ft.readExtensions(extra, 3, 0))
	require.Equal(t, 0, extra.Len())
	require.ErrorIs(t, ft.readExtensions(extra, 3, 0), io.EOF)
}

func TestLargePreviewOptions(t *testing.T) {
	cc := fieldValidationClient(t)
	cc.largeFiles = true
	require.NoError(t, os.WriteFile(filepath.Join(cc.FileRoot(), "a.txt"), []byte("test"), 0644))
	for _, option := range []byte{0, 1, 2, 3} {
		reply := one(t, HandleDownloadFile(cc, fileReq(cc, hotline.TranDownloadFile, "", "a.txt", hotline.NewField(hotline.FieldFileTransferOptions, []byte{option}))))
		size := binary.BigEndian.Uint64(reply.Field(hotline.FieldTransferSize64).Data)
		if option == 0 {
			require.Greater(t, size, uint64(4))
		} else {
			require.Equal(t, uint64(4), size)
		}
	}
}

func TestLargeAliasForks(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "dir")
	require.NoError(t, os.Mkdir(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "orig"), []byte("data"), 0644))
	side := rsrcPath(root, "orig")
	require.NoError(t, os.WriteFile(side, []byte("rsrc"), 0644))
	alias := filepath.Join(dir, "link")
	if err := os.Symlink("../orig", alias); err != nil {
		t.Skip(err)
	}
	store := NewOSFileStore(root)
	ft := &FileTransfer{FileRoot: root, Type: FileDownload, largeFiles: true, bytesSentCounter: &WriteCounter{}}
	var out bytes.Buffer
	require.NoError(t, DownloadHandler(&out, alias, ft, store, NewTestLogger(), true))
	checkDownloadForks(t, uint32(out.Len()), out.Bytes(), []byte("data"), []byte("rsrc"))
	require.NoError(t, os.Truncate(side, 1<<32))
	for _, large := range []bool{false, true} {
		n, count, err := folderTotals(store, dir, large)
		require.NoError(t, err)
		children, err := listedItemCount(store, dir, nil, large)
		require.NoError(t, err)
		require.Equal(t, count, children)
		if large {
			require.Equal(t, uint64(1<<32+4), n)
			require.Equal(t, uint64(1), count)
		} else {
			require.Zero(t, n)
			require.Zero(t, count)
		}
	}
}
