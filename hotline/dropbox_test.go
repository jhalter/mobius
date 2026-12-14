package hotline

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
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

func TestDropBoxChecksStartAtLibraryRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "Drop Box Hosting", "Files")
	box := filepath.Join(root, "Team Drop Box")
	require.NoError(t, os.MkdirAll(box, 0755))
	public := filepath.Join(root, "public.txt")
	require.NoError(t, os.WriteFile(public, []byte("public"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(box, "private"), []byte("private"), 0644))

	for _, tc := range []struct {
		name, serverRoot, accountRoot string
	}{
		{"server", root, ""},
		{"account", "other", root},
		{"symlinked account root", "other", filepath.Join(t.TempDir(), "library")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := &ClientConn{
				Account: &Account{FileRoot: tc.accountRoot},
				Server:  &Server{FS: &OSFileStore{}, Config: Config{FileRoot: tc.serverRoot}},
			}
			cc.Account.Access.Set(AccessDownloadFile)
			if cc.FileRoot() != root {
				if err := os.Symlink(root, cc.FileRoot()); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			store := cc.ReadFileStore()
			entries, err := store.ReadDir(cc.FileRoot())
			require.NoError(t, err)
			require.Len(t, entries, 2)
			_, err = store.Stat(filepath.Join(cc.FileRoot(), "Team Drop Box", "private"))
			require.ErrorIs(t, err, ErrDropBoxAccess)
			count, err := CalcItemCount(store, cc.FileRoot())
			require.NoError(t, err)
			require.Equal(t, []byte{0, 1}, count)
			ft := &FileTransfer{ClientConn: cc, FileRoot: cc.FileRoot(), Options: []byte{0, 2}, bytesSentCounter: &WriteCounter{}}
			var out bytes.Buffer
			require.NoError(t, DownloadHandler(&out, filepath.Join(cc.FileRoot(), "public.txt"), ft, cc.Server.FS, slog.Default(), true))
			require.True(t, bytes.HasPrefix(out.Bytes(), []byte("public")))
		})
	}
}

func TestDropBoxAliasListing(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "Files")
	box := filepath.Join(base, "Team Drop Box")
	inbox := filepath.Join(base, "inbox")
	for _, dir := range []string{root, box, inbox} {
		require.NoError(t, os.Mkdir(dir, 0755))
	}
	for _, dir := range []string{box, inbox} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "private"), []byte("private"), 0644))
	}
	if err := os.Symlink(inbox, filepath.Join(root, "Drop Box")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	relay := filepath.Join(base, "relay")
	require.NoError(t, os.Symlink(box, relay))
	require.NoError(t, os.Symlink(relay, filepath.Join(root, "incoming")))
	require.NoError(t, os.Symlink(filepath.Join(box, "private"), filepath.Join(root, "file-link")))

	cc := &ClientConn{Account: &Account{}, Server: &Server{FS: &OSFileStore{}, Config: Config{FileRoot: root}}}
	cc.Account.Access.Set(AccessUploadFile)
	cc.Account.Access.Set(AccessDownloadFolder)
	store := cc.ReadFileStore()
	fields, err := GetFileNameList(store, root, nil, encoding.Nop.NewEncoder(), slog.Default())
	require.NoError(t, err)
	require.Len(t, fields, 2, "only the two directory aliases should be visible")
	for i, name := range []string{"Drop Box", "incoming"} {
		var item FileNameWithInfo
		_, err := item.Write(fields[i].Data)
		require.NoError(t, err)
		require.Equal(t, name, string(item.Name))
		require.Equal(t, "fldr", string(item.Type[:]))
		require.Zero(t, item.FileSize)
		alias := filepath.Join(root, name)
		_, err = store.ReadDir(alias)
		require.ErrorIs(t, err, ErrDropBoxAccess)
		_, err = CalcItemCount(store, alias)
		require.ErrorIs(t, err, ErrDropBoxAccess)
		_, err = CalcTotalSize(store, alias)
		require.ErrorIs(t, err, ErrDropBoxAccess)

		var out bytes.Buffer
		rw := readWriter{r: bytes.NewReader([]byte{0, 1}), w: &out}
		ft := &FileTransfer{ClientConn: cc, FileRoot: root, bytesSentCounter: &WriteCounter{}}
		err = DownloadFolderHandler(rw, alias, ft, cc.Server.FS, slog.Default(), true)
		require.ErrorIs(t, err, ErrDropBoxAccess)
		require.Empty(t, out.Bytes())
	}
}
