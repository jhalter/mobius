package mobius

import (
	"bytes"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/unicode/norm"
)

// hostileNames try to lead out of the folder they are in on some operating system.
var hostileNames = []string{
	"..", ".", "", "../secret.txt", "../../secret.txt", "/secret.txt", "/../secret.txt", "//secret.txt",
	"a/../../secret.txt", "a/..", "..//", "./../secret.txt", ".. /secret.txt", " ../secret.txt",
	`..\secret.txt`, `..\..\secret.txt`, `\secret.txt`, `\\host\share`, `a\..\..\secret.txt`, `..\/secret.txt`, `a/..\secret.txt`,
	"..:secret.txt", "a:..:..:secret.txt", `C:\..\secret.txt`, `C:..\secret.txt`, "..::$DATA",
	".../x", `...\...\x`, ".. ./x", ". ./x", " /etc/x", ` \\h\s`, "...", ".\t.", "\t/etc/x", "x/.\f.", "x/.", "./.", "~/.ssh/authorized_keys", ".ssh/x",
	"\x00", "a\x00/../secret.txt", "..\x00", "...incomplete", "../secret.txt.incomplete", `a\...incomplete`,
}

// pathParts splits name the way the most lenient program could: at any system's separators,
// ignoring the spaces and dots around a part. A part of nothing else but them is not a name.
var (
	pathParts = regexp.MustCompile(`[/\\:]`)
	dotsOnly  = regexp.MustCompile(`^\s*\.[\s.]*$`)
)

// requireSafeForClients fails if any client could take name for a path out of a folder.
func requireSafeForClients(t *testing.T, name string) {
	t.Helper()
	if trimmed := strings.TrimSpace(name); name == "" || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		t.Fatalf("clients are sent the unsafe name %q", name)
	}
	for _, part := range pathParts.Split(name, -1) {
		if dotsOnly.MatchString(part) {
			t.Fatalf("clients are sent the unsafe name %q", name)
		}
	}
}

func FuzzNamesStayInTheirFolder(f *testing.F) {
	for _, name := range append(hostileNames, "AC/DC", "caf\x8e.txt", "é/日本.txt", "e\u0301/x", "\xca/", ".\xca./x") {
		f.Add([]byte(name), []byte("sub"), true)
		f.Add([]byte("sub"), []byte(name), false)
	}
	f.Fuzz(func(t *testing.T, item, name []byte, utf8 bool) {
		if len(item) > 255 || len(name) == 0 {
			t.Skip()
		}
		decoder, encoder := charmap.Macintosh.NewDecoder(), charmap.Macintosh.NewEncoder()
		if utf8 {
			decoder, encoder = encoding.Nop.NewDecoder(), encoding.Nop.NewEncoder()
		}
		const root = "/srv/Files"
		if got, err := ReadPath(root, rawFilePath(string(item)), name, decoder); err == nil {
			rest, inside := strings.CutPrefix(got, root+"/")
			// Exactly the folder and the file: no part added, dropped or cleaned away.
			if parts := strings.Split(rest, "/"); !inside || len(parts) != 2 || strings.ContainsRune(got, 0) {
				t.Fatalf("item %q, name %q lead to %q", item, name, got)
			}
			for _, part := range strings.Split(rest, "/") {
				if part == "" || part == "." || part == ".." {
					t.Fatalf("item %q, name %q lead to %q", item, name, got)
				}
			}
		}
		if got, err := new(folderUpload{PathItemCount: [2]byte{0, 1}, FileNamePath: rawFilePath(string(item))[2:]}).FormattedPath(decoder); err == nil {
			if got == "" || got == "." || got == ".." || strings.ContainsAny(got, "/\x00") {
				t.Fatalf("folder upload item %q leads to %q", item, got)
			}
		}

		// Whatever is on disk, however it got there, clients get a safe name.
		onDisk := strings.ReplaceAll(string(name), "/", ":")
		for _, onDisk := range []string{onDisk, strings.TrimSuffix(onDisk, IncompleteFileSuffix)} {
			lossy, err := decoder.String(encodeNameLossy(encoder, onDisk))
			require.NoError(t, err)
			requireSafeForClients(t, lossy)
			if encoded, err := encodeName(encoder, onDisk); err == nil {
				decoded, err := decoder.String(encoded)
				require.NoError(t, err)
				requireSafeForClients(t, decoded)
			}
		}
	})
}

// No character may turn into a separator or a dot when a name is decoded, encoded or composed.
func TestNoCharacterBecomesASeparator(t *testing.T) {
	const special = "/\\:.\x00"
	for b := range 256 {
		decoded, err := charmap.Macintosh.NewDecoder().String(string([]byte{byte(b)}))
		require.NoError(t, err)
		if b < 0x80 {
			require.Equal(t, string(rune(b)), decoded)
		} else {
			require.False(t, strings.ContainsAny(decoded, special), "byte %#x decodes to %q", b, decoded)
		}
	}
	for r := rune(0x80); r <= 0x10FFFF; r++ {
		if r >= 0xD800 && r < 0xE000 {
			continue
		}
		if composed := norm.NFC.String(string(r)); strings.ContainsAny(composed, special) {
			t.Fatalf("%U composes to %q", r, composed)
		}
		if encoded, err := charmap.Macintosh.NewEncoder().String(string(r)); err == nil && strings.ContainsAny(encoded, special) {
			t.Fatalf("%U encodes to %q", r, encoded)
		}
	}
}

func TestLocalNamesOnWindows(t *testing.T) {
	local := newLocalNameReplacer("windows")
	for _, name := range hostileNames {
		if got := local.Replace(name); validLocalName("windows", got) {
			assert.NotContains(t, got, "/")
			assert.NotContains(t, got, `\`)
			assert.NotContains(t, got, ":")
			assert.NotEmpty(t, strings.TrimRight(got, " ."))
		}
	}
	for _, name := range []string{"..", ".. ", "... ", ". .", `a\b`, "C:", "a:$DATA", "a/b", ""} {
		assert.False(t, validLocalName("windows", name), "%q", name)
	}
}

// snapshot returns the content of every file, and every folder and alias, under root.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	found := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		require.NoError(t, err)
		rel, err := filepath.Rel(root, name)
		require.NoError(t, err)
		found[rel] = entry.Type().String()
		if entry.Type().IsRegular() {
			data, err := os.ReadFile(name)
			require.NoError(t, err)
			found[rel] += string(data)
		}
		return nil
	}))
	return found
}

// No request may read, change or create anything outside the file library, or act on a file other
// than the one it names, whichever field the hostile name is in.
func TestRequestsCannotLeaveTheLibrary(t *testing.T) {
	const canary = "CANARY"
	name := func(id hotline.FieldType, s string) hotline.Field { return hotline.NewField(id, []byte(s)) }
	at := func(id hotline.FieldType, items ...string) hotline.Field {
		return hotline.NewField(id, rawFilePath(items...))
	}
	size := []hotline.Field{hotline.NewField(hotline.FieldFolderItemCount, []byte{0, 1}), hotline.NewField(hotline.FieldTransferSize, []byte{0, 0, 0, 1})}
	const fileName, filePath, newName, newPath = hotline.FieldFileName, hotline.FieldFilePath, hotline.FieldFileNewName, hotline.FieldFileNewPath
	requests := map[string]struct {
		handler HandlerFunc
		kind    hotline.TranType
		fields  func(bad string) []hotline.Field
	}{
		"list": {HandleGetFileNameList, hotline.TranGetFileNameList, func(bad string) []hotline.Field { return []hotline.Field{at(filePath, "sub", bad)} }},
		"info": {HandleGetFileInfo, hotline.TranGetFileInfo, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, bad), at(filePath, "sub")} }},
		"info, path": {HandleGetFileInfo, hotline.TranGetFileInfo, func(bad string) []hotline.Field {
			return []hotline.Field{name(fileName, "secret.txt"), at(filePath, bad)}
		}},
		"comment": {HandleSetFileInfo, hotline.TranSetFileInfo, func(bad string) []hotline.Field {
			return []hotline.Field{name(fileName, bad), name(hotline.FieldFileComment, "x")}
		}},
		"rename from":   {HandleSetFileInfo, hotline.TranSetFileInfo, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, bad), name(newName, "got")} }},
		"rename to":     {HandleSetFileInfo, hotline.TranSetFileInfo, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, "ok.txt"), name(newName, bad)} }},
		"rename folder": {HandleSetFileInfo, hotline.TranSetFileInfo, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, "sub"), name(newName, bad)} }},
		"delete":        {HandleDeleteFile, hotline.TranDeleteFile, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, bad)} }},
		"delete, path": {HandleDeleteFile, hotline.TranDeleteFile, func(bad string) []hotline.Field {
			return []hotline.Field{name(fileName, "secret.txt"), at(filePath, bad)}
		}},
		"move from":        {HandleMoveFile, hotline.TranMoveFile, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, bad), at(newPath, "sub")} }},
		"move to":          {HandleMoveFile, hotline.TranMoveFile, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, "ok.txt"), at(newPath, bad)} }},
		"alias from":       {HandleMakeAlias, hotline.TranMakeFileAlias, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, bad), at(newPath, "sub")} }},
		"alias to":         {HandleMakeAlias, hotline.TranMakeFileAlias, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, "ok.txt"), at(newPath, bad)} }},
		"new folder":       {HandleNewFolder, hotline.TranNewFolder, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, bad)} }},
		"new folder, path": {HandleNewFolder, hotline.TranNewFolder, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, "new"), at(filePath, bad)} }},
		"download":         {HandleDownloadFile, hotline.TranDownloadFile, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, bad)} }},
		"download, path": {HandleDownloadFile, hotline.TranDownloadFile, func(bad string) []hotline.Field {
			return []hotline.Field{name(fileName, "secret.txt"), at(filePath, "sub", bad)}
		}},
		"download folder": {HandleDownloadFolder, hotline.TranDownloadFldr, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, "sub"), at(filePath, bad)} }},
		"upload":          {HandleUploadFile, hotline.TranUploadFile, func(bad string) []hotline.Field { return []hotline.Field{name(fileName, bad), at(filePath, "uploads")} }},
		"upload, path": {HandleUploadFile, hotline.TranUploadFile, func(bad string) []hotline.Field {
			return []hotline.Field{name(fileName, "x"), at(filePath, "uploads", bad)}
		}},
		"upload folder":     {HandleUploadFolder, hotline.TranUploadFldr, func(bad string) []hotline.Field { return append(size, name(fileName, bad), at(filePath, "uploads")) }},
		"upload folder, at": {HandleUploadFolder, hotline.TranUploadFldr, func(bad string) []hotline.Field { return append(size, name(fileName, "x"), at(filePath, bad)) }},
	}
	for _, encodingName := range []string{"macintosh", "utf8"} {
		for request, tc := range requests {
			t.Run(encodingName+"/"+request, func(t *testing.T) {
				for _, bad := range hostileNames {
					if bad == "" && (request == "rename to" || request == "rename folder" || strings.HasPrefix(request, "move") || strings.HasPrefix(request, "alias")) {
						continue // an empty name is covered by TestItemRequestsRequireAName
					}
					base := t.TempDir()
					root := filepath.Join(base, "outer", "Files")
					require.NoError(t, os.MkdirAll(filepath.Join(root, "sub"), 0o755))
					require.NoError(t, os.MkdirAll(filepath.Join(root, "uploads"), 0o755))
					for _, file := range []string{"secret.txt", "outer/secret.txt", "outer/Files/ok.txt", "outer/Files/secret.txt", "outer/Files/sub/in.txt"} {
						require.NoError(t, os.WriteFile(filepath.Join(base, file), []byte(canary), 0o644))
					}
					before := snapshot(t, base)
					cc := newRenameTestClient(t, root, encodingName)
					cc.Account.Access = hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255}
					cc.ClientFileTransferMgr = NewClientFileTransferMgr()
					cc.Server.FileTransferMgr = NewMemFileTransferMgr()
					req := NewTransaction(tc.kind, cc.ID, tc.fields(bad)...)

					replies := tc.handler(cc, &req)

					require.Len(t, replies, 1)
					assert.NotZero(t, replies[0].ErrorCode, "%q was accepted", bad)
					assert.Equal(t, before, snapshot(t, base), "%q changed files", bad)
				}
			})
		}
	}
}

func TestFolderUploadCannotLeaveItsFolder(t *testing.T) {
	for _, utf8 := range []bool{false, true} {
		for _, bad := range hostileNames {
			for _, segments := range [][]string{{bad}, {bad, "x.txt"}, {"dir", bad}, {"dir", bad, bad, "secret.txt"}} {
				for _, isFolder := range []byte{0, 1} {
					base := t.TempDir()
					root := filepath.Join(base, "Files", "up")
					require.NoError(t, os.MkdirAll(filepath.Join(root, "dir"), 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(base, "secret.txt"), []byte("CANARY"), 0o644))
					before := snapshot(t, base)
					encodedPath := rawFilePath(segments...)
					size := len(encodedPath) + 2
					wire := append([]byte{byte(size >> 8), byte(size), 0, isFolder}, encodedPath...)
					payload := flatFileBytes("x", []byte("evil"), nil)
					fileSize := u32b(len(payload))
					wire = append(append(wire, fileSize[:]...), payload...)

					err := UploadFolderHandler(readWriter{r: bytes.NewReader(wire)}, root, folderTransfer(1, utf8),
						tempStore(), slog.New(slog.DiscardHandler), true)

					assert.ErrorIs(t, err, ErrInvalidPath, "%q", segments)
					assert.Equal(t, before, snapshot(t, base), "%q changed files", segments)
				}
			}
		}
	}
}

// Files can have got their names before Mobius checked them, or without it.
func TestHostileNamesOnDiskAreDefused(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"..:..:secret.txt", ":etc:passwd", `..\secret.txt`, `\\host\share`, "a:..:b", "...incomplete", `a\...incomplete`, "ok:file", "...", "x:.ssh"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, localNames.Replace(name)), nil, 0o644))
	}
	fields, err := readFileNameList(tempStore(), root, nil, encoding.Nop.NewEncoder(), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.Len(t, fields, 10)
	for _, field := range fields {
		var file hotline.FileNameWithInfo
		require.NoError(t, file.UnmarshalBinary(field.Data))
		requireSafeForClients(t, string(file.Name))
	}
}

func TestFolderUploadFileNeedsAName(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "up")
	require.NoError(t, os.Mkdir(root, 0o755))
	require.NoError(t, os.WriteFile(root+IncompleteFileSuffix, []byte("partial"), 0o644))
	before := snapshot(t, base)
	wire := bytes.NewReader([]byte{0, 4, 0, 0, 0, 0})
	err := UploadFolderHandler(readWriter{r: wire}, root, folderTransfer(1, true), tempStore(), slog.New(slog.DiscardHandler), true)
	assert.ErrorIs(t, err, ErrInvalidPath)
	assert.Equal(t, before, snapshot(t, base))
}

// An uploader can put any name in a file's information fork.
func TestDownloadsCarryTheNameTheyAreListedBy(t *testing.T) {
	root := t.TempDir()
	for onDisk, want := range map[string]string{"café.txt": "caf\x8e.txt", "a:b": toClientName("a:b"), "..:x": toClientName("..:x")} {
		onDisk = localNames.Replace(onDisk)
		file := filepath.Join(root, onDisk)
		require.NoError(t, os.WriteFile(file, []byte("data"), 0o644))
		for _, stored := range []string{"", "../../../evil", `..\evil`, ":::evil", "/etc/x"} {
			if stored != "" {
				info := hotline.NewInfoFork(stored, hotline.FileTime{}, hotline.FileType{TypeCode: "TEXT", CreatorCode: "TEXT"})
				data, err := info.MarshalBinary()
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(root, ".info_"+onDisk), data, 0o644))
			}
			sent, err := newDownloadFile(tempStore(), file, nil, charmap.Macintosh.NewEncoder())
			require.NoError(t, err)
			assert.Equal(t, want, string(sent.Ffo.Info.Name), "stored name %q", stored)
		}
	}
}

// An alias leads to the item it was made for, also when the file root is a relative path. The
// system reads a relative alias from the folder that it is in, so one that held the root as given
// would lead to another place, which can be outside the library if the root starts with "..".
func TestAliasUnderRelativeRootLeadsToItsItem(t *testing.T) {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "run", "deep"), 0o755))
	t.Chdir(filepath.Join(base, "run", "deep"))
	root := filepath.Join("..", "..", "config", "Files")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.txt"), []byte("A"), 0o644))
	cc := newRenameTestClient(t, root, "utf8")
	cc.Account.Access.Set(hotline.AccessMakeAlias)
	req := NewTransaction(hotline.TranMakeFileAlias, cc.ID,
		hotline.NewField(hotline.FieldFileName, []byte("a.txt")),
		hotline.NewField(hotline.FieldFileNewPath, rawFilePath("sub")))

	replies := HandleMakeAlias(cc, &req)

	require.Len(t, replies, 1)
	require.Zero(t, replies[0].ErrorCode)
	data, err := os.ReadFile(filepath.Join(root, "sub", "a.txt"))
	require.NoError(t, err)
	assert.Equal(t, "A", string(data))
	target, err := os.Readlink(filepath.Join(root, "sub", "a.txt"))
	require.NoError(t, err)
	assert.True(t, filepath.IsAbs(target), "alias target %q", target)
}
