package hotline

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDropBoxFolderStream(t *testing.T) {
	store := NewMemFileStore()
	require.NoError(t, store.WriteFile("share/Drop Box/hidden/private", []byte("secret"), 0644))
	require.NoError(t, store.WriteFile("share/public", []byte("visible"), 0644))
	cc := &ClientConn{Account: &Account{}, Server: &Server{FS: store}}
	ft := &FileTransfer{ClientConn: cc, bytesSentCounter: &WriteCounter{}}
	// One initial action and one file. Any extra header would require another action.
	var out bytes.Buffer
	rw := readWriter{r: bytes.NewReader([]byte{0, 1, 0, 1, 0, 3}), w: &out}
	require.NoError(t, DownloadFolderHandler(rw, "share", ft, store, slog.Default(), true))
	require.Contains(t, out.String(), "visible")
	require.NotContains(t, out.String(), "Drop Box")
	require.NotContains(t, out.String(), "secret")
}

func TestDropBoxPermissionRevokedBeforeTransfer(t *testing.T) {
	store := NewMemFileStore()
	require.NoError(t, store.WriteFile("share/Drop Box/doc", []byte("secret"), 0644))
	cc := &ClientConn{
		Account: &Account{}, ClientFileTransferMgr: NewClientFileTransferMgr(),
		Server: &Server{FS: store, FileTransferMgr: NewMemFileTransferMgr()},
	}
	cc.Account.Access.Set(AccessDownloadFile)
	cc.Account.Access.Set(AccessDownloadFolder)
	downloadOnly := cc.Account.Access
	cc.Account.Access.Set(AccessViewDropBoxes)
	file := cc.NewFileTransfer(FileDownload, "share", []byte("doc"), EncodeFilePath("Drop Box"), nil)
	folder := cc.NewFileTransfer(FolderDownload, "share", []byte("Drop Box"), nil, nil)
	cc.SetAccountAccess(downloadOnly)
	var out bytes.Buffer
	err := DownloadHandler(&out, "share/Drop Box/doc", file, store, slog.Default(), true)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	require.Empty(t, out.Bytes())
	rw := readWriter{r: bytes.NewReader([]byte{0, 1}), w: &out}
	err = DownloadFolderHandler(rw, "share/Drop Box", folder, store, slog.Default(), true)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	require.Empty(t, out.Bytes())
}

func TestDropBoxAliases(t *testing.T) {
	root := t.TempDir()
	box := filepath.Join(root, "Drop Box")
	require.NoError(t, os.Mkdir(box, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(box, "doc"), []byte("secret"), 0644))
	file := filepath.Join(root, "file-link")
	dir := filepath.Join(root, "dir-link")
	if err := os.Symlink("Drop Box", dir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	require.NoError(t, os.Symlink(filepath.Join("dir-link", "doc"), file))

	cc := &ClientConn{Account: &Account{}, Server: &Server{FS: &OSFileStore{}}}
	store := cc.ReadFileStore()
	_, err := store.ReadDir(dir)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	_, err = store.Stat(filepath.Join(dir, "doc"))
	require.ErrorIs(t, err, ErrDropBoxAccess)
	_, err = store.Open(file)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	_, err = store.ReadFile(file)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	_, err = CalcItemCount(store, dir)
	require.ErrorIs(t, err, ErrDropBoxAccess)
	count, err := CalcItemCount(store, root)
	require.NoError(t, err)
	require.Equal(t, []byte{0, 0}, count)
	size, err := CalcTotalSize(store, root)
	require.NoError(t, err)
	require.Equal(t, []byte{0, 0, 0, 0}, size)

	partial := filepath.Join(root, "partial")
	require.NoError(t, os.Symlink(file, partial+IncompleteFileSuffix))
	_, err = NewFile(store, partial, 0)
	require.ErrorIs(t, err, ErrDropBoxAccess)

	cc.Account.Access.Set(AccessViewDropBoxes)
	data, err := cc.ReadFileStore().ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "secret", string(data))
}
