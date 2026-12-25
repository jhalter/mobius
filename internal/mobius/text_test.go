package mobius

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/unicode/norm"
)

// folderTransfer returns a folder transfer for a client that uses Mac Roman or UTF-8.
func folderTransfer(items int, utf8 bool) *FileTransfer {
	server := &Server{TextDecoder: charmap.Macintosh.NewDecoder(), TextEncoder: charmap.Macintosh.NewEncoder()}
	if utf8 {
		server.TextDecoder, server.TextEncoder = encoding.Nop.NewDecoder(), encoding.Nop.NewEncoder()
	}
	return &FileTransfer{ClientConn: &ClientConn{Server: server, Account: &Account{}}, FolderItemCount: items, bytesSentCounter: &WriteCounter{}}
}

func TestFolderUploadDecodesNames(t *testing.T) {
	for name, tc := range map[string]struct {
		sent string
		utf8 bool
	}{
		"Mac Roman": {"caf\x8e.txt", false},
		"UTF-8":     {"café.txt", true},
	} {
		t.Run(name, func(t *testing.T) {
			var wire []byte
			for _, file := range []string{tc.sent, "after.txt"} {
				count, encodedPath := encodeFolderUploadPath(file)
				size := len(encodedPath) + 4
				wire = append(wire, byte(size>>8), byte(size), 0, 0, byte(count>>8), byte(count))
				wire = append(wire, encodedPath...)
				payload := flatFileBytes(file, []byte("data"), nil)
				fileSize := u32b(len(payload))
				wire = append(append(wire, fileSize[:]...), payload...)
			}
			root := t.TempDir()
			require.NoError(t, UploadFolderHandler(readWriter{r: bytes.NewReader(wire)}, root, folderTransfer(2, tc.utf8),
				&OSFileStore{}, slog.New(slog.DiscardHandler), false))
			for _, file := range []string{"café.txt", "after.txt"} {
				data, err := os.ReadFile(filepath.Join(root, file))
				require.NoError(t, err)
				assert.Equal(t, "data", string(data))
			}
		})
	}
}

func TestFolderDownloadEncodesNames(t *testing.T) {
	for name, tc := range map[string]struct {
		onDisk, want string
		utf8         bool
	}{
		"Mac Roman":        {"café.txt", "caf\x8e.txt", false},
		"separate accent":  {norm.NFD.String("café.txt"), "caf\x8e.txt", false},
		"not in Mac Roman": {"é日本.txt", "\x8e__.txt", false},
		"UTF-8":            {"é日本.txt", "é日本.txt", true},
	} {
		t.Run(name, func(t *testing.T) {
			store := NewMemFileStore()
			require.NoError(t, store.WriteFile(filepath.Join("share", tc.onDisk), []byte("data"), 0644))
			server, client := net.Pipe()
			t.Cleanup(func() { _ = client.Close() })
			require.NoError(t, client.SetDeadline(time.Now().Add(10*time.Second)))
			errCh := make(chan error, 1)
			go func() {
				errCh <- DownloadFolderHandler(server, "share", folderTransfer(0, tc.utf8), store, slog.New(slog.DiscardHandler), false)
				_ = server.Close()
			}()
			got := runFolderDownloadClient(t, client, 1)
			require.NoError(t, <-errCh)
			assert.Equal(t, tc.want, got[0].name)
		})
	}
}

// macStore finds a file by either form of an accent, as macOS does.
type macStore struct{ FileStore }

func (s macStore) Stat(name string) (os.FileInfo, error) {
	info, err := s.FileStore.Stat(name)
	if err != nil {
		return s.FileStore.Stat(norm.NFD.String(name))
	}
	return info, nil
}

func TestListingNamesWithSeparateAccents(t *testing.T) {
	names := func(store FileStore, encoder *encoding.Encoder) (names []string) {
		fields, err := GetFileNameList(store, "share", nil, encoder, slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.NoError(t, err)
		for _, field := range fields {
			var file hotline.FileNameWithInfo
			require.NoError(t, file.UnmarshalBinary(field.Data))
			names = append(names, string(file.Name))
		}
		return names
	}
	apart := norm.NFD.String("café.txt")
	store := NewMemFileStore()
	require.NoError(t, store.WriteFile(filepath.Join("share", apart), []byte("data"), 0644))
	require.NoError(t, store.WriteFile("share/日本.txt", []byte("data"), 0644))

	assert.Equal(t, []string{"caf\x8e.txt"}, names(macStore{store}, charmap.Macintosh.NewEncoder()))
	assert.Empty(t, names(store, charmap.Macintosh.NewEncoder()), "clients could not open it")
	assert.ElementsMatch(t, []string{apart, "日本.txt"}, names(store, encoding.Nop.NewEncoder()))
}
