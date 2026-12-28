package mobius

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests exercise the file-transfer handlers (UploadHandler,
// DownloadFolderHandler, UploadFolderHandler) and, transitively, the fork
// writers in file_wrapper.go. They drive the real handlers against an
// OSFileStore backed by a temp dir so that the resource/info fork sidecar
// files land on disk and can be asserted.
//
// The folder handlers speak an interactive, lock-step protocol with the
// client. Those tests run the handler in a goroutine over one half of a
// net.Pipe and script the client on the other half.

// u32b encodes n as a big-endian [4]byte.
func u32b(n int) [4]byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(n))
	return b
}

// readWriter adapts a reader and writer into an io.ReadWriter for the transfer
// handlers. A nil Writer discards writes (UploadHandler never writes back).
type readWriter struct {
	r io.Reader
	w io.Writer
}

func (rw readWriter) Read(p []byte) (int, error) { return rw.r.Read(p) }
func (rw readWriter) Write(p []byte) (int, error) {
	if rw.w == nil {
		return len(p), nil
	}
	return rw.w.Write(p)
}

// flatFileBytes builds the on-wire flattened file object a client sends when
// uploading a file: FFO header + info fork + data fork header + data, followed
// by the resource fork header + resource bytes when rsrc is non-nil. This
// mirrors exactly what ReceiveFile consumes.
func flatFileBytes(name string, data, rsrc []byte) []byte {
	ffo := &hotline.FlattenedFileObject{
		ForkCount: 2,
		Info:      hotline.NewInfoFork(name, hotline.FileTime{}, hotline.FileType{TypeCode: "TEXT", CreatorCode: "TEXT"}),
		DataHeader: hotline.ForkHeader{
			ForkType: hotline.ForkTypeDATA,
			DataSize: uint32(len(data)),
		},
	}
	if rsrc != nil {
		ffo.ForkCount = 3
	}

	// FlattenedFileObject.Read emits everything through the data fork header
	// but not the data itself or the resource fork.
	b, _ := ffo.MarshalBinary()
	b = append(b, data...)

	if rsrc != nil {
		hdr, _ := hotline.ForkHeader{ForkType: hotline.ForkTypeMACR, DataSize: uint32(len(rsrc))}.MarshalBinary()
		b = append(b, hdr...)
		b = append(b, rsrc...)
	}
	return b
}

// writeInfoFork writes a valid .info_<name> sidecar.
func writeInfoFork(t *testing.T, dir, name string) {
	t.Helper()
	info := hotline.NewInfoFork(name, hotline.FileTime{}, hotline.FileType{TypeCode: "TEXT", CreatorCode: "TEXT"})
	b, err := info.MarshalBinary()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf(InfoForkNameTemplate, name)), b, 0644))
}

func rsrcPath(dir, name string) string {
	return filepath.Join(dir, fmt.Sprintf(RsrcForkNameTemplate, name))
}

// openWriters is a store that counts the writers it has given out and that are not closed yet.
type openWriters struct {
	FileStore
	open atomic.Int32
}

type countedWriter struct {
	io.WriteCloser
	closed sync.Once
	open   *atomic.Int32
}

func (w *countedWriter) Close() error {
	w.closed.Do(func() { w.open.Add(-1) })
	return w.WriteCloser.Close()
}

func (s *openWriters) OpenFile(name string, flag int, perm fs.FileMode) (io.WriteCloser, error) {
	w, err := s.FileStore.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	s.open.Add(1)
	return &countedWriter{WriteCloser: w, open: &s.open}, nil
}

// An upload leaves no writer open, however it ends: a store that writes in the background would
// go on waiting for each.
func TestUploadHandlerClosesItsWriters(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	whole := flatFileBytes("greeting.txt", []byte("the quick brown fox"), []byte("resource-fork-bytes"))

	for name, sent := range map[string][]byte{
		"a whole upload":                 whole,
		"one cut short in the resource":  whole[:len(whole)-4],
		"one cut short in the data fork": whole[:len(whole)-30],
		"one that sends nothing":         nil,
	} {
		t.Run(name, func(t *testing.T) {
			store := &openWriters{FileStore: tempStore()}
			dst := filepath.Join(t.TempDir(), "greeting.txt")
			ft := &FileTransfer{bytesSentCounter: &WriteCounter{}}

			err := UploadHandler(readWriter{r: bytes.NewReader(sent)}, dst, ft, store, logger, true)

			assert.Equal(t, len(sent) == len(whole), err == nil)
			assert.Zero(t, store.open.Load())
		})
	}

	t.Run("one whose resource fork cannot be opened", func(t *testing.T) {
		store := &openWriters{FileStore: tempStore()}
		dir := t.TempDir()
		dst := filepath.Join(dir, "greeting.txt")
		require.NoError(t, os.Mkdir(rsrcPath(dir, "greeting.txt"), 0o755)) // a folder where the fork goes
		ft := &FileTransfer{bytesSentCounter: &WriteCounter{}}

		require.Error(t, UploadHandler(readWriter{r: bytes.NewReader(whole)}, dst, ft, store, logger, true))
		assert.Zero(t, store.open.Load())
	})
}

func TestUploadHandler(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("uploads a new file with data and resource forks", func(t *testing.T) {
		dir := t.TempDir()
		fileStore := tempStore()
		dst := filepath.Join(dir, "greeting.txt")

		data := []byte("the quick brown fox")
		rsrc := []byte("resource-fork-bytes")

		ft := &FileTransfer{bytesSentCounter: &WriteCounter{}}
		rwc := readWriter{r: bytes.NewReader(flatFileBytes("greeting.txt", data, rsrc))}

		require.NoError(t, UploadHandler(rwc, dst, ft, fileStore, logger, true))

		// Data fork committed to the final path; the .incomplete temp file is
		// renamed away.
		got, err := os.ReadFile(dst)
		require.NoError(t, err)
		assert.Equal(t, data, got)
		_, err = os.Stat(dst + IncompleteFileSuffix)
		assert.True(t, os.IsNotExist(err), "incomplete file should be renamed away")

		// Resource and info fork sidecars written.
		gotRsrc, err := os.ReadFile(rsrcPath(dir, "greeting.txt"))
		require.NoError(t, err)
		assert.Equal(t, rsrc, gotRsrc)
		_, err = os.Stat(filepath.Join(dir, fmt.Sprintf(InfoForkNameTemplate, "greeting.txt")))
		require.NoError(t, err, "info fork sidecar should be written")

		// The data bytes are counted through the transfer counter.
		assert.Equal(t, int64(len(data)+len(rsrc)), ft.bytesSentCounter.Total)
	})

	t.Run("uploads without preserving forks", func(t *testing.T) {
		dir := t.TempDir()
		fileStore := tempStore()
		dst := filepath.Join(dir, "plain.txt")
		data := []byte("plain data")

		ft := &FileTransfer{bytesSentCounter: &WriteCounter{}}
		rwc := readWriter{r: bytes.NewReader(flatFileBytes("plain.txt", data, nil))}

		require.NoError(t, UploadHandler(rwc, dst, ft, fileStore, logger, false))

		got, err := os.ReadFile(dst)
		require.NoError(t, err)
		assert.Equal(t, data, got)

		// preserveForks == false: no sidecar forks created.
		_, err = os.Stat(rsrcPath(dir, "plain.txt"))
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("commits fork data on a backend that only persists on Close", func(t *testing.T) {
		// MemFileStore's writers buffer and only commit on Close. This guards
		// against regressing the fork writers being left unclosed, which would
		// silently drop the resource and info forks on such backends.
		fileStore := NewMemFileStore()
		dst := "/files/note.txt"

		data := []byte("body")
		rsrc := []byte("rsrc")

		ft := &FileTransfer{bytesSentCounter: &WriteCounter{}}
		rwc := readWriter{r: bytes.NewReader(flatFileBytes("note.txt", data, rsrc))}

		require.NoError(t, UploadHandler(rwc, dst, ft, fileStore, logger, true))

		got, err := fileStore.ReadFile(dst)
		require.NoError(t, err)
		assert.Equal(t, data, got)

		gotRsrc, err := fileStore.ReadFile("/files/" + fmt.Sprintf(RsrcForkNameTemplate, "note.txt"))
		require.NoError(t, err, "resource fork must be committed")
		assert.Equal(t, rsrc, gotRsrc)

		_, err = fileStore.ReadFile("/files/" + fmt.Sprintf(InfoForkNameTemplate, "note.txt"))
		require.NoError(t, err, "info fork must be committed")
	})

	t.Run("refuses to overwrite an existing file", func(t *testing.T) {
		dir := t.TempDir()
		fileStore := tempStore()
		dst := filepath.Join(dir, "exists.txt")
		require.NoError(t, os.WriteFile(dst, []byte("original"), 0644))

		ft := &FileTransfer{bytesSentCounter: &WriteCounter{}}
		rwc := readWriter{r: bytes.NewReader(flatFileBytes("exists.txt", []byte("new data"), nil))}

		err := UploadHandler(rwc, dst, ft, fileStore, logger, true)
		require.Error(t, err)

		// The existing file is left untouched.
		got, err := os.ReadFile(dst)
		require.NoError(t, err)
		assert.Equal(t, []byte("original"), got)
	})
}

// downloadedFile is a file a scripted folder-download client received.
type downloadedFile struct {
	name string
	data []byte
	rsrc []byte
	dir  bool
}

// readFolderDownloadHeader reads one FolderItemHeader (Size[2] then Size bytes of
// Type[2] + FilePath) and returns the decoded relative name and whether it is a
// directory.
func readFolderDownloadHeader(t *testing.T, conn io.Reader) (name string, isDir bool) {
	t.Helper()
	var sizeBuf [2]byte
	_, err := io.ReadFull(conn, sizeBuf[:])
	require.NoError(t, err)
	body := make([]byte, binary.BigEndian.Uint16(sizeBuf[:]))
	_, err = io.ReadFull(conn, body)
	require.NoError(t, err)

	var fp hotline.FilePath
	err = fp.UnmarshalBinary(body[2:])
	require.NoError(t, err)
	return filepath.Join(fp...), body[1] == 1
}

// runFolderDownloadClient scripts the client side of DownloadFolderHandler over
// conn, expecting exactly nExpected item headers, and returns what it received.
func runFolderDownloadClient(t *testing.T, conn net.Conn, nExpected int) []downloadedFile {
	t.Helper()

	// The server's first read is an unused pre-walk action.
	_, err := conn.Write(hotline.FolderActionSendFile.Bytes())
	require.NoError(t, err)

	var got []downloadedFile
	for i := 0; i < nExpected; i++ {
		name, isDir := readFolderDownloadHeader(t, conn)

		if isDir {
			// Tell the server to advance to the next item.
			_, err = conn.Write(hotline.FolderActionNextFile.Bytes())
			require.NoError(t, err)
			got = append(got, downloadedFile{name: name, dir: true})
			continue
		}

		// Request the file.
		_, err = conn.Write(hotline.FolderActionSendFile.Bytes())
		require.NoError(t, err)

		// Server sends the 4-byte transfer size, then the flattened file
		// object, then the raw data fork, then (if 3 forks) the resource fork.
		var xferSize [4]byte
		_, err = io.ReadFull(conn, xferSize[:])
		require.NoError(t, err)

		var ffo hotline.FlattenedFileObject
		_, err = ffo.ReadFrom(conn)
		require.NoError(t, err)

		data := make([]byte, ffo.DataHeader.DataSize)
		_, err = io.ReadFull(conn, data)
		require.NoError(t, err)

		var rsrc []byte
		if ffo.ForkCount == 3 {
			rhBytes := make([]byte, 16)
			_, err = io.ReadFull(conn, rhBytes)
			require.NoError(t, err)
			var rh hotline.ForkHeader
			require.NoError(t, rh.UnmarshalBinary(rhBytes))
			rsrc = make([]byte, rh.DataSize)
			_, err = io.ReadFull(conn, rsrc)
			require.NoError(t, err)
		}

		// Tell the server to advance to the next item.
		_, err = conn.Write(hotline.FolderActionNextFile.Bytes())
		require.NoError(t, err)

		got = append(got, downloadedFile{name: name, data: data, rsrc: rsrc})
	}
	return got
}

func TestFolderDownloadAliases(t *testing.T) {
	base := t.TempDir()
	// The path used by the aliases and the canonical root have different
	// spellings even on hosts where the temporary directory is not a symlink.
	require.NoError(t, os.Mkdir(filepath.Join(base, "real"), 0755))
	if err := os.Symlink("real", filepath.Join(base, "storage")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	backing := filepath.Join(base, "storage", "Drop Box Hosting", "Files")
	target := filepath.Join(backing, "Shared")
	require.NoError(t, os.MkdirAll(target, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(target, "doc.txt"), []byte("abc"), 0644))
	library := filepath.Join(base, "Library")
	require.NoError(t, os.Symlink(backing, library))
	require.NoError(t, os.Symlink("Shared", filepath.Join(backing, "direct")))
	require.NoError(t, os.Symlink("direct", filepath.Join(backing, "chain")))
	require.NoError(t, os.Symlink(target, filepath.Join(backing, "absolute")))

	for _, tc := range []struct {
		name, root, alias string
		canView           bool
	}{
		{"relative link", backing, "direct", false},
		{"chained links", backing, "chain", false},
		{"chained links with permission", backing, "chain", true},
		{"linked library and absolute folder link", library, "absolute", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := &ClientConn{Account: &Account{}, Server: &Server{FS: tempStore(), Config: Config{FileRoot: tc.root}}}
			cc.Account.Access.Set(hotline.AccessDownloadFolder)
			if tc.canView {
				cc.Account.Access.Set(hotline.AccessViewDropBoxes)
			}
			store := cc.ReadFileStore()
			root := filepath.Join(tc.root, tc.alias)
			entries, err := store.ReadDir(root)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			count, err := CalcItemCount(store, root)
			require.NoError(t, err)
			assert.Equal(t, []byte{0, 1}, count)
			size, err := CalcTotalSize(store, root)
			require.NoError(t, err)
			assert.Equal(t, []byte{0, 0, 0, 3}, size)

			server, client := net.Pipe()
			t.Cleanup(func() { _ = client.Close() })
			require.NoError(t, client.SetDeadline(time.Now().Add(10*time.Second)))
			ft := &FileTransfer{ClientConn: cc, FileRoot: tc.root, bytesSentCounter: &WriteCounter{}}
			errCh := make(chan error, 1)
			go func() {
				errCh <- DownloadFolderHandler(server, root, ft, cc.Server.FS, slog.Default(), true)
				_ = server.Close()
			}()
			got := runFolderDownloadClient(t, client, 1)
			require.NoError(t, <-errCh)
			require.Equal(t, []downloadedFile{{name: "doc.txt", data: []byte("abc"), rsrc: []byte{}}}, got)
		})
	}
}

func TestDownloadFolderHandler(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("skips dot directories and their contents", func(t *testing.T) {
		store := NewMemFileStore()
		require.NoError(t, store.WriteFile("share/.hidden/private.txt", []byte("secret"), 0644))
		require.NoError(t, store.WriteFile("share/public.txt", []byte("ok"), 0644))
		require.NoError(t, store.WriteFile(rsrcPath("share", "public.txt"), []byte("fork"), 0644))

		count, err := CalcItemCount(store, "share")
		require.NoError(t, err)
		assert.Equal(t, uint16(1), binary.BigEndian.Uint16(count))
		total, err := CalcTotalSize(store, "share")
		require.NoError(t, err)
		assert.Equal(t, uint32(6), binary.BigEndian.Uint32(total))

		// Request every file offered, including the hidden one if it leaks.
		actions := hotline.FolderActionNextFile.Bytes()
		for range 2 {
			actions = append(actions, hotline.FolderActionSendFile.Bytes()...)
			actions = append(actions, hotline.FolderActionNextFile.Bytes()...)
		}
		var out bytes.Buffer
		rw := readWriter{r: bytes.NewReader(actions), w: &out}
		ft := &FileTransfer{bytesSentCounter: &WriteCounter{}}
		require.NoError(t, DownloadFolderHandler(rw, "share", ft, store, logger, true))
		assert.NotContains(t, out.String(), "secret")
		name, isDir := readFolderDownloadHeader(t, &out)
		require.Equal(t, "public.txt", name)
		require.False(t, isDir)
		var size uint32
		require.NoError(t, binary.Read(&out, binary.BigEndian, &size))
		checkDownloadForks(t, size, out.Bytes(), []byte("ok"), []byte("fork"))
	})

	t.Run("streams a folder tree including a subdir and a resource fork", func(t *testing.T) {
		dir := t.TempDir()
		fileStore := tempStore()

		root := filepath.Join(dir, "share")
		require.NoError(t, os.Mkdir(root, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "a.txt"), []byte("aaa"), 0644))
		// Give a.txt a resource fork and an information fork.
		require.NoError(t, os.WriteFile(rsrcPath(root, "a.txt"), []byte("RRRR"), 0644))
		writeInfoFork(t, root, "a.txt")
		require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "sub", "b.txt"), []byte("bbbbb"), 0644))

		serverConn, clientConn := net.Pipe()
		require.NoError(t, clientConn.SetDeadline(time.Now().Add(10*time.Second)))

		ft := &FileTransfer{bytesSentCounter: &WriteCounter{}}
		errCh := make(chan error, 1)
		go func() {
			errCh <- DownloadFolderHandler(serverConn, root, ft, fileStore, logger, true)
			_ = serverConn.Close()
		}()

		// Walk visits: share, .rsrc_a.txt (dot, skipped), .info_a.txt (dot,
		// skipped), a.txt, sub, sub/b.txt -> 3 headers reach the client.
		got := runFolderDownloadClient(t, clientConn, 3)
		require.NoError(t, <-errCh)

		byName := map[string]downloadedFile{}
		for _, f := range got {
			byName[f.name] = f
		}

		require.Contains(t, byName, "a.txt")
		assert.Equal(t, []byte("aaa"), byName["a.txt"].data)
		assert.Equal(t, []byte("RRRR"), byName["a.txt"].rsrc)

		require.Contains(t, byName, "sub")
		assert.True(t, byName["sub"].dir)

		require.Contains(t, byName, filepath.Join("sub", "b.txt"))
		assert.Equal(t, []byte("bbbbb"), byName[filepath.Join("sub", "b.txt")].data)
	})

	t.Run("resumes each fork from its own offset", func(t *testing.T) {
		store := NewMemFileStore()
		require.NoError(t, store.WriteFile("share/a.txt", []byte("0123456789"), 0644))
		require.NoError(t, store.WriteFile(rsrcPath("share", "a.txt"), []byte("RSRC"), 0644))
		frd := hotline.FileResumeData{Forks: []hotline.ForkOffset{
			{Fork: hotline.ForkTypeMACR, Offset: 2},
			{Fork: hotline.ForkTypeDATA, Offset: 4},
		}}
		resume, err := frd.MarshalBinary()
		require.NoError(t, err)
		actions := append(hotline.FolderActionSendFile.Bytes(), hotline.FolderActionResumeFile.Bytes()...)
		actions = binary.BigEndian.AppendUint16(actions, uint16(len(resume)))
		actions = append(actions, resume...)
		actions = append(actions, hotline.FolderActionNextFile.Bytes()...)

		var out bytes.Buffer
		ft := &FileTransfer{bytesSentCounter: &WriteCounter{}}
		rw := readWriter{r: bytes.NewReader(actions), w: &out}
		require.NoError(t, DownloadFolderHandler(rw, "share", ft, store, logger, true))
		name, isDir := readFolderDownloadHeader(t, &out)
		require.Equal(t, "a.txt", name)
		require.False(t, isDir)
		var size uint32
		require.NoError(t, binary.Read(&out, binary.BigEndian, &size))
		checkDownloadForks(t, size, out.Bytes(), []byte("456789"), []byte("RC"))
		assert.Equal(t, int64(8), ft.bytesSentCounter.Total)
	})
}

// folderUploadItem describes one item a scripted client offers during an
// UploadFolderHandler run.
type folderUploadItem struct {
	relPath string // e.g. "top.txt" or "sub/inner.txt"
	isDir   bool
	data    []byte
	rsrc    []byte
}

// encodeFolderUploadPath encodes relPath into the FileNamePath wire form:
// for each segment, a 2-byte separator + 1-byte length + segment bytes.
func encodeFolderUploadPath(relPath string) (pathItemCount int, encoded []byte) {
	var buf bytes.Buffer
	var count int
	for _, seg := range strings.Split(filepath.ToSlash(relPath), "/") {
		if seg == "" {
			continue
		}
		buf.Write([]byte{0, 0})       // separator
		buf.WriteByte(byte(len(seg))) // segment length
		buf.WriteString(seg)          // segment bytes
		count++
	}
	return count, buf.Bytes()
}

// runFolderUploadClient scripts the client side of UploadFolderHandler.
func runFolderUploadClient(t *testing.T, conn net.Conn, items []folderUploadItem) {
	t.Helper()

	// Server opens the flow by telling the client to send the first item.
	action := make([]byte, 2)
	_, err := io.ReadFull(conn, action)
	require.NoError(t, err)

	for i, item := range items {
		pathCount, encPath := encodeFolderUploadPath(item.relPath)

		dataSize := len(encPath) + 4
		hdr := make([]byte, 0, dataSize+2)
		hdr = append(hdr, byte(dataSize>>8), byte(dataSize)) // DataSize[2]
		if item.isDir {
			hdr = append(hdr, 0, 1) // IsFolder
		} else {
			hdr = append(hdr, 0, 0)
		}
		hdr = append(hdr, byte(pathCount>>8), byte(pathCount)) // PathItemCount[2]
		hdr = append(hdr, encPath...)
		_, err := conn.Write(hdr)
		require.NoError(t, err)

		// Read the server's next-action response.
		_, err = io.ReadFull(conn, action)
		require.NoError(t, err)

		if item.isDir {
			continue // server Mkdir'd and told us to advance
		}

		switch hotline.FolderAction(binary.BigEndian.Uint16(action)) {
		case hotline.FolderActionNextFile:
			// Server already has this file; nothing more to send.
			continue
		case hotline.FolderActionSendFile:
			base := filepath.Base(item.relPath)
			size := u32b(len(item.data))
			_, err = conn.Write(size[:])
			require.NoError(t, err)
			_, err = conn.Write(flatFileBytes(base, item.data, item.rsrc))
			require.NoError(t, err)

			// Server tells us to advance to the next item. As Hotline Server 1.9.1, it says
			// nothing after the last one.
			if i == len(items)-1 {
				break
			}
			_, err = io.ReadFull(conn, action)
			require.NoError(t, err)
		default:
			t.Fatalf("unexpected server action %v", action)
		}
	}
}

func TestUploadFolderHandler(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("receives a folder tree with a nested file and resource fork", func(t *testing.T) {
		dir := t.TempDir()
		fileStore := tempStore()
		dst := filepath.Join(dir, "incoming")

		items := []folderUploadItem{
			{relPath: "top.txt", data: []byte("TOP"), rsrc: []byte("TR")},
			{relPath: "sub", isDir: true},
			{relPath: filepath.Join("sub", "inner.txt"), data: []byte("INNER")},
		}

		ft := &FileTransfer{
			bytesSentCounter: &WriteCounter{},
			FolderItemCount:  len(items),
		}

		serverConn, clientConn := net.Pipe()
		require.NoError(t, clientConn.SetDeadline(time.Now().Add(10*time.Second)))

		errCh := make(chan error, 1)
		go func() {
			errCh <- UploadFolderHandler(serverConn, dst, ft, fileStore, logger, true)
			_ = serverConn.Close()
		}()

		runFolderUploadClient(t, clientConn, items)
		require.NoError(t, <-errCh)

		top, err := os.ReadFile(filepath.Join(dst, "top.txt"))
		require.NoError(t, err)
		assert.Equal(t, []byte("TOP"), top)

		gotRsrc, err := os.ReadFile(rsrcPath(dst, "top.txt"))
		require.NoError(t, err)
		assert.Equal(t, []byte("TR"), gotRsrc)

		subInfo, err := os.Stat(filepath.Join(dst, "sub"))
		require.NoError(t, err)
		assert.True(t, subInfo.IsDir())

		inner, err := os.ReadFile(filepath.Join(dst, "sub", "inner.txt"))
		require.NoError(t, err)
		assert.Equal(t, []byte("INNER"), inner)
	})

	t.Run("skips a file that already exists", func(t *testing.T) {
		dir := t.TempDir()
		fileStore := tempStore()
		dst := filepath.Join(dir, "incoming")
		require.NoError(t, os.Mkdir(dst, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dst, "dup.txt"), []byte("keep me"), 0644))

		items := []folderUploadItem{
			{relPath: "dup.txt", data: []byte("should be ignored")},
		}

		ft := &FileTransfer{
			bytesSentCounter: &WriteCounter{},
			FolderItemCount:  len(items),
		}

		serverConn, clientConn := net.Pipe()
		require.NoError(t, clientConn.SetDeadline(time.Now().Add(10*time.Second)))

		errCh := make(chan error, 1)
		go func() {
			errCh <- UploadFolderHandler(serverConn, dst, ft, fileStore, logger, true)
			_ = serverConn.Close()
		}()

		runFolderUploadClient(t, clientConn, items)
		require.NoError(t, <-errCh)

		// The pre-existing file is left untouched.
		got, err := os.ReadFile(filepath.Join(dst, "dup.txt"))
		require.NoError(t, err)
		assert.Equal(t, []byte("keep me"), got)
	})

	t.Run("resumes a partially uploaded file", func(t *testing.T) {
		dir := t.TempDir()
		fileStore := tempStore()
		dst := filepath.Join(dir, "incoming")
		require.NoError(t, os.Mkdir(dst, 0755))
		// A prior, interrupted upload left a partial .incomplete file.
		require.NoError(t, os.WriteFile(filepath.Join(dst, "resume.txt"+IncompleteFileSuffix), []byte("012"), 0644))

		ft := &FileTransfer{
			bytesSentCounter: &WriteCounter{},
			FolderItemCount:  1,
		}

		serverConn, clientConn := net.Pipe()
		require.NoError(t, clientConn.SetDeadline(time.Now().Add(10*time.Second)))

		errCh := make(chan error, 1)
		go func() {
			errCh <- UploadFolderHandler(serverConn, dst, ft, fileStore, logger, true)
			_ = serverConn.Close()
		}()

		action := make([]byte, 2)
		_, err := io.ReadFull(clientConn, action) // initial "send next" from server
		require.NoError(t, err)

		// Offer the file the server already has partially.
		pathCount, encPath := encodeFolderUploadPath("resume.txt")
		dataSize := len(encPath) + 4
		hdr := []byte{byte(dataSize >> 8), byte(dataSize), 0, 0, byte(pathCount >> 8), byte(pathCount)}
		hdr = append(hdr, encPath...)
		_, err = clientConn.Write(hdr)
		require.NoError(t, err)

		// Server detects the partial file and asks to resume.
		_, err = io.ReadFull(clientConn, action)
		require.NoError(t, err)
		require.Equal(t, byte(hotline.FolderActionResumeFile), action[1])

		// Server sends resume data (2-byte length prefix + payload); consume it.
		resumeLen := make([]byte, 2)
		_, err = io.ReadFull(clientConn, resumeLen)
		require.NoError(t, err)
		resumeData := make([]byte, binary.BigEndian.Uint16(resumeLen))
		_, err = io.ReadFull(clientConn, resumeData)
		require.NoError(t, err)

		// Send the remaining data fork; it is appended to the partial file.
		size := u32b(3)
		_, err = clientConn.Write(size[:])
		require.NoError(t, err)
		_, err = clientConn.Write(flatFileBytes("resume.txt", []byte("345"), nil))
		require.NoError(t, err)

		// The file was the last item: the server says nothing more, completing the run.
		require.NoError(t, <-errCh)

		got, err := os.ReadFile(filepath.Join(dst, "resume.txt"))
		require.NoError(t, err)
		assert.Equal(t, []byte("012345"), got)
	})
}

func TestFileTransfer_ItemCount(t *testing.T) {
	ft := &FileTransfer{FolderItemCount: 256}
	assert.Equal(t, 256, ft.ItemCount())
}

func TestMemFileTransferMgr_Lifecycle(t *testing.T) {
	cc := &ClientConn{ClientFileTransferMgr: NewClientFileTransferMgr()}
	cc.Server = &Server{FileTransferMgr: NewMemFileTransferMgr()}

	ft := cc.NewFileTransfer(FileDownload, "/root", []byte("f"), []byte("p"), []byte{0, 0, 0, 1})
	require.NotNil(t, ft)

	// Add assigns a random reference number and registers the transfer.
	assert.Len(t, cc.ClientFileTransferMgr.Get(FileDownload), 1)

	got, err := cc.Server.FileTransferMgr.Claim(ft.RefNum)
	require.NoError(t, err)
	assert.Equal(t, ft, got)
	assert.Len(t, cc.ClientFileTransferMgr.Get(FileDownload), 1, "a running transfer stays in Get Info")

	_, err = cc.Server.FileTransferMgr.Claim(ft.RefNum)
	assert.ErrorIs(t, err, ErrTransferUnknown, "a reference number can be claimed only once")

	cc.Server.FileTransferMgr.Done(ft)
	assert.Empty(t, cc.ClientFileTransferMgr.Get(FileDownload))
	assert.NotPanics(t, func() { cc.Server.FileTransferMgr.Done(ft) }, "Done is idempotent")
}

func TestMemFileTransferMgr_ClaimUnknown(t *testing.T) {
	_, err := NewMemFileTransferMgr().Claim(FileTransferID{1, 2, 3, 4})
	assert.ErrorIs(t, err, ErrTransferUnknown)
}

// Connections presenting the same reference number at once must get the transfer only once.
func TestMemFileTransferMgr_ConcurrentClaims(t *testing.T) {
	cc := &ClientConn{ClientFileTransferMgr: NewClientFileTransferMgr()}
	cc.Server = &Server{FileTransferMgr: NewMemFileTransferMgr()}
	ft := cc.NewFileTransfer(FileDownload, "/root", []byte("f"), []byte("p"), []byte{0, 0, 0, 1})

	const claimers = 16
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		claimed int
	)
	start := make(chan struct{})
	for range claimers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := cc.Server.FileTransferMgr.Claim(ft.RefNum); err == nil {
				mu.Lock()
				claimed++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	assert.Equal(t, 1, claimed)
}

func TestMemFileTransferMgr_RemovePending(t *testing.T) {
	srv := &Server{FileTransferMgr: NewMemFileTransferMgr()}
	leaver := &ClientConn{Server: srv, ClientFileTransferMgr: NewClientFileTransferMgr()}
	stayer := &ClientConn{Server: srv, ClientFileTransferMgr: NewClientFileTransferMgr()}

	pending := leaver.NewFileTransfer(FileDownload, "/root", []byte("a"), nil, nil)
	running := leaver.NewFileTransfer(FileDownload, "/root", []byte("b"), nil, nil)
	other := stayer.NewFileTransfer(FileDownload, "/root", []byte("c"), nil, nil)
	_, err := srv.FileTransferMgr.Claim(running.RefNum)
	require.NoError(t, err)

	srv.FileTransferMgr.RemovePending(leaver)

	_, err = srv.FileTransferMgr.Claim(pending.RefNum)
	assert.ErrorIs(t, err, ErrTransferUnknown, "the leaver's pending transfer is gone")
	assert.Len(t, leaver.ClientFileTransferMgr.Get(FileDownload), 1, "only the running transfer is still listed")
	got, err := srv.FileTransferMgr.Claim(other.RefNum)
	require.NoError(t, err, "other sessions' transfers are untouched")
	assert.Equal(t, other, got)
}

// A transfer claimed after its session ended is refused, and leaves the owner's list.
func TestHandleFileTransfer_OwnerGone(t *testing.T) {
	srv, err := NewServer(WithConfig(Config{BannerFile: "banner.jpg"}), WithLogger(NewTestLogger()))
	require.NoError(t, err)
	srv.SetBanner([]byte("banner"))
	cc := &ClientConn{Server: srv, Account: &Account{Login: "guest"}, ClientFileTransferMgr: NewClientFileTransferMgr()}
	srv.ClientMgr.Add(cc)
	ft := cc.NewFileTransfer(BannerDownload, "", nil, nil, nil)
	srv.ClientMgr.Delete(cc.ID) // the session ends without RemovePending having run yet

	var header, payload bytes.Buffer
	header.Write(bannerTransferHeader(t, ft.RefNum))
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Skip the legacy transfer-close delay.
	err = srv.handleFileTransfer(ctx, readWriter{r: &header, w: &payload})

	assert.ErrorIs(t, err, errFileTransferReference)
	assert.ErrorIs(t, err, ErrTransferOwnerGone)
	assert.Empty(t, payload.Bytes())
	assert.Empty(t, cc.ClientFileTransferMgr.Get(BannerDownload))
}

// A reference number already pending is never reused: Add draws again.
func TestMemFileTransferMgr_AddRetriesCollisions(t *testing.T) {
	draws := [][4]byte{{1, 1, 1, 1}, {1, 1, 1, 1}, {2, 2, 2, 2}}
	ftm := NewMemFileTransferMgr()
	ftm.readRand = func(b []byte) {
		copy(b, draws[0][:])
		draws = draws[1:]
	}
	cc := &ClientConn{ClientFileTransferMgr: NewClientFileTransferMgr()}
	cc.Server = &Server{FileTransferMgr: ftm}

	first := cc.NewFileTransfer(FileDownload, "/root", []byte("a"), nil, nil)
	second := cc.NewFileTransfer(FileDownload, "/root", []byte("b"), nil, nil)

	assert.Equal(t, [4]byte{1, 1, 1, 1}, first.RefNum)
	assert.Equal(t, [4]byte{2, 2, 2, 2}, second.RefNum)
	got, err := ftm.Claim(first.RefNum)
	require.NoError(t, err)
	assert.Equal(t, first, got, "the first transfer was not replaced")
}

// fakeClock returns a time that tests advance by hand.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newExpiryTestMgr() (*MemFileTransferMgr, *fakeClock, *ClientConn) {
	clock := &fakeClock{t: time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)}
	ftm := NewMemFileTransferMgr()
	ftm.now = clock.now
	cc := &ClientConn{ClientFileTransferMgr: NewClientFileTransferMgr()}
	cc.Server = &Server{FileTransferMgr: ftm}
	return ftm, clock, cc
}

func TestMemFileTransferMgr_ExpiresAfterFiveMinutes(t *testing.T) {
	ftm, clock, cc := newExpiryTestMgr()

	prompt := cc.NewFileTransfer(FileDownload, "/root", []byte("a"), nil, nil)
	late := cc.NewFileTransfer(FileDownload, "/root", []byte("b"), nil, nil)

	clock.advance(5*time.Minute - time.Second)
	got, err := ftm.Claim(prompt.RefNum)
	require.NoError(t, err, "a number is valid until five minutes have passed")
	assert.Equal(t, prompt, got)

	clock.advance(time.Second)
	_, err = ftm.Claim(late.RefNum)
	assert.ErrorIs(t, err, ErrTransferExpired)
	assert.Len(t, cc.ClientFileTransferMgr.Get(FileDownload), 1, "the expired transfer left Get Info; the claimed one stays until Done")

	_, err = ftm.Claim(late.RefNum)
	assert.ErrorIs(t, err, ErrTransferUnknown, "an expired number is gone")
}

// Expired transfers that nobody presents are removed when later transfers are added.
func TestMemFileTransferMgr_SweepsExpired(t *testing.T) {
	ftm, clock, cc := newExpiryTestMgr()
	ftm.ttl = 10 * time.Second

	abandoned := cc.NewFileTransfer(FileDownload, "/root", []byte("a"), nil, nil)

	// Expired, but less than the sweep interval after the last sweep: still present.
	clock.advance(30 * time.Second)
	cc.NewFileTransfer(FileDownload, "/root", []byte("b"), nil, nil)
	assert.Contains(t, ftm.fileTransfers, FileTransferID(abandoned.RefNum), "sweeps run at most once a minute")

	clock.advance(31 * time.Second)
	cc.NewFileTransfer(FileDownload, "/root", []byte("c"), nil, nil)
	assert.NotContains(t, ftm.fileTransfers, FileTransferID(abandoned.RefNum))
	assert.Len(t, ftm.fileTransfers, 1, "only the newest transfer is still pending")
	assert.Len(t, cc.ClientFileTransferMgr.Get(FileDownload), 1, "swept transfers leave Get Info")
}

// A transfer in progress is not cut off by expiry: only the wait for the connection is timed.
func TestMemFileTransferMgr_ClaimedTransfersDoNotExpire(t *testing.T) {
	ftm, clock, cc := newExpiryTestMgr()

	running := cc.NewFileTransfer(FileDownload, "/root", []byte("a"), nil, nil)
	_, err := ftm.Claim(running.RefNum)
	require.NoError(t, err)

	clock.advance(time.Hour)
	cc.NewFileTransfer(FileDownload, "/root", []byte("b"), nil, nil) // triggers a sweep
	assert.Len(t, cc.ClientFileTransferMgr.Get(FileDownload), 2, "the running transfer is still listed")
}

// The transfer port refuses an expired number.
func TestHandleFileTransfer_Expired(t *testing.T) {
	srv, err := NewServer(WithConfig(Config{BannerFile: "banner.jpg"}), WithLogger(NewTestLogger()))
	require.NoError(t, err)
	srv.SetBanner([]byte("banner"))
	clock := &fakeClock{t: time.Now()}
	ftm := NewMemFileTransferMgr()
	ftm.now = clock.now
	srv.FileTransferMgr = ftm
	cc := &ClientConn{Server: srv, Account: &Account{Login: "guest"}, ClientFileTransferMgr: NewClientFileTransferMgr()}
	srv.ClientMgr.Add(cc)
	ft := cc.NewFileTransfer(BannerDownload, "", nil, nil, nil)
	clock.advance(defaultPendingTransferTTL)

	var header, payload bytes.Buffer
	header.Write(bannerTransferHeader(t, ft.RefNum))
	err = srv.handleFileTransfer(context.Background(), readWriter{r: &header, w: &payload})

	assert.ErrorIs(t, err, errFileTransferReference)
	assert.ErrorIs(t, err, ErrTransferExpired)
	assert.Empty(t, payload.Bytes())
}
