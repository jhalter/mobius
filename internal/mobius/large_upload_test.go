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

// The Large File extension lets a client choose how it fills in the classic
// parts of the handshake. Released clients differ, so each form is accepted.
func TestLargeHandshakeForms(t *testing.T) {
	const big = 1<<32 + 17
	wide := func(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }
	for _, tc := range []struct {
		name      string
		kind      FileTransferType
		agreed    uint64 // the size from the control connection
		word, low uint32
		extension []byte
		wantErr   string
		wantSize  int64 // of an upload
	}{
		// With an extended size, the legacy length is zero or the same size.
		{name: "upload, both lengths", kind: FileUpload, word: 3, low: 500, extension: wide(500), wantSize: 500},
		{name: "upload, extended length only", kind: FileUpload, word: 3, extension: wide(big), wantSize: big},
		{name: "upload, legacy length only", kind: FileUpload, word: 9, low: 500, wantSize: 500},
		{name: "file download, both lengths", kind: FileDownload, agreed: 900, word: 3, low: 900, extension: wide(900)},
		{name: "file download, wrong extended length", kind: FileDownload, agreed: 900, word: 3, low: 900, extension: wide(901), wantErr: "inconsistent transfer length 901"},

		// The transfer type in the high half is not a flag.
		{name: "folder download, type 1", kind: FolderDownload, agreed: 900, word: 0x10001, low: 900},
		{name: "folder download, type 0", kind: FolderDownload, agreed: 900, word: 1, low: 900},
		{name: "folder upload, type 1", kind: FolderUpload, agreed: 900, word: 0x10001, low: 900},
		{name: "large folder download, type 1", kind: FolderDownload, agreed: big, word: 0x10003, extension: wide(big)},
		{name: "folder download, type 1, upload flag", kind: FolderDownload, agreed: 900, word: 0x10009, low: 900, wantErr: "invalid large transfer flags 0x10009"},
		{name: "folder upload, type 1, resume flag", kind: FolderUpload, agreed: 900, word: 0x10005, low: 900, wantErr: "invalid large transfer flags 0x10005"},
		{name: "folder download, type 1, unknown flag", kind: FolderDownload, agreed: 900, word: 0x10011, low: 900, wantErr: "invalid large transfer flags 0x10011"},
		{name: "folder download, type 1, no flags", kind: FolderDownload, agreed: 900, word: 0x10000, wantErr: "invalid large transfer flags 0x10000"},

		// Only a file upload needs a length.
		{name: "folder download, no length", kind: FolderDownload, agreed: 900, word: 1},
		{name: "folder upload, no length", kind: FolderUpload, agreed: 900, word: 1},
		{name: "large folder download, type 1, no length", kind: FolderDownload, agreed: big, word: 0x10001},
		{name: "folder download, extended length of zero", kind: FolderDownload, agreed: 900, word: 3, extension: wide(0)},
		{name: "file download, no length", kind: FileDownload, agreed: 900, word: 1},
		{name: "large file download, no length", kind: FileDownload, agreed: big, word: 1},
		{name: "folder download, wrong length", kind: FolderDownload, agreed: 900, word: 0x10001, low: 901, wantErr: "inconsistent transfer length 901"},
		{name: "folder upload, wrong length", kind: FolderUpload, agreed: 900, word: 1, low: 899, wantErr: "inconsistent transfer length 899"},
		{name: "file download, wrong length", kind: FileDownload, agreed: 900, word: 1, low: 901, wantErr: "inconsistent transfer length 901"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ft := &FileTransfer{Type: tc.kind, largeFiles: true, TransferSize: transferLength(tc.agreed)}
			r := bytes.NewReader(tc.extension)
			err := ft.readExtensions(r, tc.word, tc.low)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Zero(t, r.Len(), "the extension is consumed")
			require.Equal(t, tc.wantSize, ft.upload.size)
		})
	}
}

// A client that fills in the handshake as in the classic protocol, with the
// transfer type and no length, and only adds the large file flag.
func TestLargeDownloadWithClassicHandshake(t *testing.T) {
	for _, tc := range []struct {
		name    string
		request hotline.TranType
		target  string
		word    uint32
		script  []byte // what the client sends after the handshake
	}{
		{name: "file", request: hotline.TranDownloadFile, target: "a.txt", word: 1},
		{name: "folder", request: hotline.TranDownloadFldr, target: "dir", word: 0x10001, script: []byte{0, 3, 0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := fieldValidationClient(t)
			cc.largeFiles = true
			dir := filepath.Join(cc.FileRoot(), "dir")
			require.NoError(t, os.Mkdir(dir, 0755))
			for _, name := range []string{filepath.Join(cc.FileRoot(), "a.txt"), filepath.Join(dir, "a.txt")} {
				require.NoError(t, os.WriteFile(name, []byte("contents"), 0644))
			}
			handler := HandleDownloadFile
			if tc.request == hotline.TranDownloadFldr {
				handler = HandleDownloadFolder
			}
			reply := one(t, handler(cc, fileReq(cc, tc.request, "", tc.target)))
			require.NotZero(t, binary.BigEndian.Uint64(reply.Field(hotline.FieldTransferSize64).Data))

			handshake := append([]byte(hotline.HTXF), reply.Field(hotline.FieldRefNum).Data...)
			handshake = binary.BigEndian.AppendUint32(handshake, 0)
			handshake = binary.BigEndian.AppendUint32(handshake, tc.word)
			var sent bytes.Buffer
			err := cc.Server.handleFileTransfer(t.Context(), readWriter{r: bytes.NewReader(append(handshake, tc.script...)), w: &sent})
			require.NoError(t, err)
			require.Contains(t, sent.String(), "contents")
		})
	}
}
