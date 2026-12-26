package mobius

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
)

// companionNames name the companion files that hold the details of victim.txt. Some filesystems
// ignore letter case, or invisible characters, when they look up a name.
var companionNames = []string{".info_victim.txt", ".rsrc_victim.txt", ".INFO_victim.txt", ".Rsrc_victim.txt", ".info_", ".in\u200cfo_victim.txt"}

func TestClientsCannotNameCompanionFiles(t *testing.T) {
	name := func(id hotline.FieldType, s string) hotline.Field { return hotline.NewField(id, []byte(s)) }
	at := func(id hotline.FieldType, items ...string) hotline.Field {
		return hotline.NewField(id, rawFilePath(items...))
	}
	for request, tc := range map[string]struct {
		handler HandlerFunc
		kind    hotline.TranType
		fields  func(bad string) []hotline.Field
	}{
		"upload": {HandleUploadFile, hotline.TranUploadFile, func(bad string) []hotline.Field { return []hotline.Field{name(hotline.FieldFileName, bad)} }},
		"upload folder": {HandleUploadFolder, hotline.TranUploadFldr, func(bad string) []hotline.Field {
			return []hotline.Field{name(hotline.FieldFileName, bad), hotline.NewField(hotline.FieldFolderItemCount, []byte{0, 1}), hotline.NewField(hotline.FieldTransferSize, []byte{0, 0, 0, 1})}
		}},
		"new folder": {HandleNewFolder, hotline.TranNewFolder, func(bad string) []hotline.Field { return []hotline.Field{name(hotline.FieldFileName, bad)} }},
		"rename": {HandleSetFileInfo, hotline.TranSetFileInfo, func(bad string) []hotline.Field {
			return []hotline.Field{name(hotline.FieldFileName, "junk"), name(hotline.FieldFileNewName, bad)}
		}},
		"move": {HandleMoveFile, hotline.TranMoveFile, func(bad string) []hotline.Field {
			return []hotline.Field{name(hotline.FieldFileName, bad), at(hotline.FieldFilePath, "sub"), at(hotline.FieldFileNewPath)}
		}},
		"alias": {HandleMakeAlias, hotline.TranMakeFileAlias, func(bad string) []hotline.Field {
			return []hotline.Field{name(hotline.FieldFileName, bad), at(hotline.FieldFilePath, "sub"), at(hotline.FieldFileNewPath)}
		}},
		"download": {HandleDownloadFile, hotline.TranDownloadFile, func(bad string) []hotline.Field {
			return []hotline.Field{name(hotline.FieldFileName, bad), at(hotline.FieldFilePath, "sub")}
		}},
	} {
		t.Run(request, func(t *testing.T) {
			// The name of a partial upload is the server's own as well: a list would show a
			// finished "victim.txt.incomplete" as a second victim.txt.
			reserved := append([]string{"victim.txt.incomplete", "victim.txt.INCOMPLETE", ".incomplete"}, companionNames...)
			for _, bad := range reserved {
				root := t.TempDir()
				require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
				for _, file := range []string{"victim.txt", "junk", "sub/" + bad} {
					require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte("junk"), 0o644))
				}
				before := snapshot(t, root)
				cc := newRenameTestClient(t, root, "utf8")
				cc.Account.Access = hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255}
				cc.ClientFileTransferMgr = NewClientFileTransferMgr()
				cc.Server.FileTransferMgr = NewMemFileTransferMgr()
				req := NewTransaction(tc.kind, cc.ID, tc.fields(bad)...)

				replies := tc.handler(cc, &req)

				require.Len(t, replies, 1)
				assert.NotZero(t, replies[0].ErrorCode, "%q was accepted", bad)
				assert.Equal(t, before, snapshot(t, root), "%q changed files", bad)
			}
		})
	}
	// Names that only look similar are fine.
	for _, good := range []string{"info_x", ".information", "a.info_b", ".rsrc", "incomplete", "a.incomplete.txt", "incomplete.txt"} {
		_, err := decodeName(encoding.Nop.NewDecoder(), []byte(good))
		assert.NoError(t, err, good)
	}
}

func TestFolderUploadCannotStoreCompanionFiles(t *testing.T) {
	for _, bad := range companionNames {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(root, "victim.txt"), []byte("data"), 0o644))
		before := snapshot(t, root)
		encodedPath := rawFilePath(bad)
		wire := append([]byte{0, byte(len(encodedPath) + 2), 0, 0}, encodedPath...)
		payload := flatFileBytes("x", []byte("junk"), nil)
		fileSize := u32b(len(payload))
		wire = append(append(wire, fileSize[:]...), payload...)

		err := UploadFolderHandler(readWriter{r: bytes.NewReader(wire)}, root, folderTransfer(1, true), tempStore(), slog.New(slog.DiscardHandler), true)

		assert.ErrorIs(t, err, ErrInvalidPath, bad)
		assert.Equal(t, before, snapshot(t, root), bad)
	}
}

// One file whose companion is damaged, or is not a file, must not make the folder unusable.
func TestDamagedCompanionFiles(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, file string){
		"junk": func(t *testing.T, file string) { require.NoError(t, os.WriteFile(file, []byte("junk"), 0o644)) },
		"long junk": func(t *testing.T, file string) {
			require.NoError(t, os.WriteFile(file, bytes.Repeat([]byte{0xff}, 500), 0o644))
		},
		"folder": func(t *testing.T, file string) { require.NoError(t, os.Mkdir(file, 0o755)) },
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for _, file := range []string{"a.txt", "victim.txt", "z.txt"} {
				require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte("data"), 0o644))
			}
			damage(t, filepath.Join(root, ".info_victim.txt"))
			var log bytes.Buffer

			fields, err := readFileNameList(tempStore(), root, []string{`^\.`}, encoding.Nop.NewEncoder(), slog.New(slog.NewTextHandler(&log, nil)))

			require.NoError(t, err)
			require.Len(t, fields, 3)
			for i, want := range []string{"a.txt", "victim.txt", "z.txt"} {
				var file hotline.FileNameWithInfo
				require.NoError(t, file.UnmarshalBinary(fields[i].Data))
				assert.Equal(t, want, string(file.Name))
				assert.Equal(t, hotline.FileTypeFromFilename(want).TypeCode, file.Type)
				assert.EqualValues(t, 4, file.Size)
			}
			assert.Contains(t, log.String(), "victim.txt")
			assert.NotContains(t, log.String(), "a.txt")
		})
	}
}

// Saving a comment replaces a companion that holds nothing usable.
func TestCommentRepairsADamagedCompanionFile(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "victim.txt"), []byte("data"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".info_victim.txt"), []byte("junk"), 0o644))
	cc := newRenameTestClient(t, root, "utf8")
	req := NewTransaction(hotline.TranSetFileInfo, cc.ID, hotline.NewField(hotline.FieldFileName, []byte("victim.txt")),
		hotline.NewField(hotline.FieldFileComment, []byte("hello")))
	require.Zero(t, HandleSetFileInfo(cc, &req)[0].ErrorCode)

	file, err := NewFile(tempStore(), filepath.Join(root, "victim.txt"), 0)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(file.Ffo.Info.Comment))
	assert.NoError(t, file.infoErr)
}

// vanishingStore loses a companion file between finding it and reading it, once.
type vanishingStore struct {
	OSFileStore
	reads int
}

func (s *vanishingStore) ReadFile(name string) ([]byte, error) {
	if s.reads++; s.reads == 1 {
		return nil, &os.PathError{Op: "open", Path: name, Err: os.ErrNotExist}
	}
	return s.OSFileStore.ReadFile(name)
}

// A file that moves while it is listed is looked at again, not listed without its details.
func TestListIsReadAgainWhenACompanionFileVanishes(t *testing.T) {
	root := t.TempDir()
	info := hotline.NewInfoFork("a.txt", hotline.FileTime{}, hotline.FileType{TypeCode: "APPL", CreatorCode: "HTLC"})
	data, err := info.MarshalBinary()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.txt"), []byte("data"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".info_a.txt"), data, 0o644))
	store := &vanishingStore{}
	store.AllowRoot(root)

	fields, err := GetFileNameList(store, root, []string{`^\.`}, encoding.Nop.NewEncoder(), slog.New(slog.DiscardHandler))

	require.NoError(t, err)
	require.Len(t, fields, 1)
	var file hotline.FileNameWithInfo
	require.NoError(t, file.UnmarshalBinary(fields[0].Data))
	assert.Equal(t, "APPL", string(file.Type[:]))
	assert.Equal(t, 2, store.reads)
}
