package mobius

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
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

func TestLargeUploadResume(t *testing.T) {
	const offset = 1<<32 + 7
	for _, mode := range []string{"raw", "flattened", "rewrite", "changed length", "changed content", "bad echo"} {
		t.Run(mode, func(t *testing.T) {
			cc := fieldValidationClient(t)
			cc.largeFiles = true
			name := filepath.Join(cc.FileRoot(), "big.img")
			part := name + IncompleteFileSuffix
			f, err := os.Create(part)
			require.NoError(t, err)
			_, err = f.WriteAt([]byte("before"), offset-6)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			side := rsrcPath(cc.FileRoot(), "big.img")
			require.NoError(t, os.WriteFile(side, []byte("old fork"), 0644))
			reply := one(t, HandleUploadFile(cc, fileReq(cc, hotline.TranUploadFile, "", "big.img", hotline.NewField(hotline.FieldFileTransferOptions, []byte{1}))))
			require.Equal(t, uint64(offset), binary.BigEndian.Uint64(reply.Field(hotline.FieldOffset64).Data))
			var resume hotline.FileResumeData
			require.NoError(t, resume.UnmarshalBinary(reply.Field(hotline.FieldFileResumeData).Data))
			require.Equal(t, uint32(math.MaxUint32), resume.Forks[0].Offset)
			require.Zero(t, resume.Forks[1].Offset)
			d := hotline.PartialDigest(reply.Field(hotline.FieldPartialDigest).Data)
			ft, err := cc.Server.FileTransferMgr.Claim(FileTransferID(reply.Field(hotline.FieldRefNum).Data))
			require.NoError(t, err)
			payload := []byte("tail")
			digest := &d
			switch mode {
			case "bad echo":
				d[12] ^= 1
			case "rewrite":
				digest = nil
			case "flattened":
				payload = flatFileBytes("big.img", payload, []byte("new"))
			}
			hdr := hotline.LargeUploadHeader(ft.RefNum, uint64(len(payload)), mode == "flattened", digest)
			err = ft.readExtensions(bytes.NewReader(hdr[16:]), binary.BigEndian.Uint32(hdr[12:]), binary.BigEndian.Uint32(hdr[8:]))
			if mode == "bad echo" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if mode == "changed length" {
				require.NoError(t, os.Truncate(part, 3))
			}
			if mode == "changed content" {
				f, err := os.OpenFile(part, os.O_WRONLY, 0644)
				require.NoError(t, err)
				_, err = f.WriteAt([]byte("!"), offset-1)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}
			err = UploadHandler(bytes.NewBuffer(payload), name, ft, cc.Server.FS, cc.Logger, true)
			if mode == "changed length" || mode == "changed content" {
				require.Error(t, err)
				require.NoFileExists(t, name)
				require.FileExists(t, part)
				fork, err := os.ReadFile(side)
				require.NoError(t, err)
				require.Equal(t, "old fork", string(fork))
				return
			}
			require.NoError(t, err)
			require.NoFileExists(t, part)
			result, err := os.Open(name)
			require.NoError(t, err)
			defer func() { _ = result.Close() }()
			info, err := result.Stat()
			require.NoError(t, err)
			expected := int64(offset + 4)
			if mode == "rewrite" {
				expected = 4
			}
			require.Equal(t, expected, info.Size())
			var tail [4]byte
			_, err = result.ReadAt(tail[:], expected-4)
			require.NoError(t, err)
			require.Equal(t, "tail", string(tail[:]))
			if mode == "flattened" {
				fork, err := os.ReadFile(side)
				require.NoError(t, err)
				require.Equal(t, "new", string(fork))
			} else {
				require.NoFileExists(t, side)
			}
		})
	}
}

func TestLargeUploadFieldsAndFraming(t *testing.T) {
	cc := fieldValidationClient(t)
	cc.largeFiles = true
	const size = 1<<32 + 17
	fields := []hotline.Field{hotline.NewField(hotline.FieldTransferSize, be32(math.MaxUint32)), hotline.NewSizeField(hotline.FieldTransferSize64, size)}
	reply := one(t, HandleUploadFile(cc, fileReq(cc, hotline.TranUploadFile, "", "a", fields...)))
	require.Equal(t, fields[0].Data, reply.Field(hotline.FieldTransferSize).Data)
	require.Equal(t, fields[1].Data, reply.Field(hotline.FieldTransferSize64).Data)
	f, err := cc.Server.FileTransferMgr.Claim(FileTransferID(reply.Field(hotline.FieldRefNum).Data))
	require.NoError(t, err)
	for _, flags := range []uint32{0, 2, 4, 5, 8, 13, 17} {
		require.Error(t, f.readExtensions(bytes.NewReader(nil), flags, 0))
	}
	require.NoError(t, f.readExtensions(bytes.NewReader(fields[1].Data), 11, 0))
	require.Equal(t, int64(size), f.upload.size)
	require.True(t, f.upload.flattened)
	fields = append(fields, hotline.NewField(hotline.FieldFolderItemCount, []byte{255, 255}), hotline.NewSizeField(hotline.FieldFolderItemCount64, 70000))
	reply = one(t, HandleUploadFolder(cc, fileReq(cc, hotline.TranUploadFldr, "", "folder", fields...)))
	folder, err := cc.Server.FileTransferMgr.Claim(FileTransferID(reply.Field(hotline.FieldRefNum).Data))
	require.NoError(t, err)
	require.Equal(t, 70000, folder.ItemCount())
	require.Error(t, folder.readExtensions(bytes.NewReader(nil), 9, 0))
	require.NoError(t, folder.readExtensions(bytes.NewReader(fields[1].Data), 3, 0))
}

// Even a complete-looking low word cannot promote a truncated large object.
func TestLargeUploadTruncatedFork(t *testing.T) {
	store := NewMemFileStore()
	name := "/files/a"
	b := flatFileBytes("a", []byte("tail"), nil)
	binary.BigEndian.PutUint32(b[len(b)-16:], 1)
	ft := &FileTransfer{Type: FileUpload, largeFiles: true, upload: uploadHeader{size: int64(len(b)) + 1<<32, flattened: true}, bytesSentCounter: &WriteCounter{}}
	err := UploadHandler(bytes.NewBuffer(b), name, ft, store, NewTestLogger(), true)
	require.Error(t, err)
	_, err = store.Stat(name)
	require.ErrorIs(t, err, os.ErrNotExist)
	got, err := store.ReadFile(name + IncompleteFileSuffix)
	require.NoError(t, err)
	require.Equal(t, "tail", string(got))
}

func TestLargeUploadFolderAdvisoryLengths(t *testing.T) {
	var wire bytes.Buffer
	for i, name := range []string{"one", "two"} {
		h, err := (hotline.FolderItemHeader{Path: []string{name}}).MarshalBinary()
		require.NoError(t, err)
		wire.Write(h)
		wire.Write(be32(uint32(i)))
		wire.Write(flatFileBytes(name, []byte(name), []byte("rsrc")))
	}
	store := NewMemFileStore()
	ft := &FileTransfer{Type: FolderUpload, largeFiles: true, FolderItemCount: 2, TransferSize: be32(14), bytesSentCounter: &WriteCounter{}}
	require.NoError(t, UploadFolderHandler(readWriter{r: &wire}, "/files", ft, store, NewTestLogger(), true))
	require.Zero(t, wire.Len())
	for _, name := range []string{"one", "two"} {
		data, err := store.ReadFile("/files/" + name)
		require.NoError(t, err)
		require.Equal(t, name, string(data))
		resource, err := store.ReadFile(rsrcPath("/files", name))
		require.NoError(t, err)
		require.Equal(t, "rsrc", string(resource))
	}
}

func TestLargeFolderUploadRestartsUnrepresentableFork(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "item")
	side := rsrcPath(root, "item")
	store := NewOSFileStore(root)
	for _, p := range []string{path + IncompleteFileSuffix, side} {
		require.NoError(t, os.WriteFile(p, nil, 0644))
		require.NoError(t, os.Truncate(p, 1<<32+10))
	}
	require.Zero(t, uploadResumeData(store, path, 0, true).Forks[1].Offset)
	h, err := (hotline.FolderItemHeader{Path: []string{"item"}}).MarshalBinary()
	require.NoError(t, err)
	b := append(h, be32(0)...)
	b = append(b, flatFileBytes("item", []byte("new"), []byte("rsrc"))...)
	ft := &FileTransfer{Type: FolderUpload, largeFiles: true, FolderItemCount: 1, bytesSentCounter: &WriteCounter{}}
	require.NoError(t, UploadFolderHandler(readWriter{r: bytes.NewReader(b)}, root, ft, store, NewTestLogger(), true))
	for p, want := range map[string]string{path: "new", side: "rsrc"} {
		fi, err := os.Stat(p)
		require.NoError(t, err)
		require.Equal(t, int64(len(want)), fi.Size())
		got, err := os.ReadFile(p)
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
}

// The client can finish writing before the server checks the partial. An
// ordinary EOF in that case would be indistinguishable from a saved file.
func TestRejectedUploadResetsConnection(t *testing.T) {
	for _, transport := range []string{"TCP", "TLS"} {
		t.Run(transport, func(t *testing.T) {
			cc := fieldValidationClient(t)
			cc.largeFiles = true
			name := filepath.Join(cc.FileRoot(), "big.img")
			part := name + IncompleteFileSuffix
			require.NoError(t, os.WriteFile(part, []byte("aaaa"), 0644))
			reply := one(t, HandleUploadFile(cc, fileReq(cc, hotline.TranUploadFile, "", "big.img", hotline.NewField(hotline.FieldFileTransferOptions, []byte{1}))))
			digest := hotline.PartialDigest(reply.Field(hotline.FieldPartialDigest).Data)
			ref := [4]byte(reply.Field(hotline.FieldRefNum).Data)
			require.NoError(t, os.WriteFile(part, []byte("bbbb"), 0644))

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { _ = ln.Close() }()
			client, err := net.Dial("tcp", ln.Addr().String())
			require.NoError(t, err)
			defer func(conn net.Conn) { _ = conn.Close() }(client)
			server, err := ln.Accept()
			require.NoError(t, err)
			defer func(conn net.Conn) { _ = conn.Close() }(server)
			if transport == "TLS" {
				certPEM, keyPEM := certificatePair(t, 1)
				pair, err := tls.X509KeyPair(certPEM, keyPEM)
				require.NoError(t, err)
				roots := x509.NewCertPool()
				require.True(t, roots.AppendCertsFromPEM(certPEM))
				client = tls.Client(client, &tls.Config{ServerName: "localhost", RootCAs: roots})
				server = tls.Server(server, &tls.Config{Certificates: []tls.Certificate{pair}})
			}
			require.NoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))
			done := make(chan error, 1)
			go func() {
				done <- cc.Server.handleFileTransfer(t.Context(), server)
				_ = server.Close()
			}()
			payload := flatFileBytes("big.img", []byte("tail"), nil)
			header := hotline.LargeUploadHeader(ref, uint64(len(payload)), true, &digest)
			_, err = client.Write(append(header, payload...))
			if err == nil {
				err = client.(interface{ CloseWrite() error }).CloseWrite()
			}
			if err == nil {
				_, err = io.Copy(io.Discard, client)
			}
			require.ErrorContains(t, <-done, "partial contents changed")
			require.Error(t, err)
			require.NotErrorIs(t, err, os.ErrDeadlineExceeded)
			require.NoFileExists(t, name)
			got, err := os.ReadFile(part)
			require.NoError(t, err)
			require.Equal(t, "bbbb", string(got))
		})
	}
}
