package mobius

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jhalter/hotline"
	"golang.org/x/text/encoding"
	"golang.org/x/text/unicode/norm"
)

func fileTypeFromInfo(info fs.FileInfo) (ft hotline.FileType) {
	if info.IsDir() {
		ft.CreatorCode = "n/a "
		ft.TypeCode = "fldr"
	} else {
		ft = hotline.FileTypeFromFilename(info.Name())
	}

	return ft
}

func GetFileNameList(fileStore FileStore, path string, ignoreList []string, encoder *encoding.Encoder, logger *slog.Logger) (fields []hotline.Field, err error) {
	return getFileNameList(false, fileStore, path, ignoreList, encoder, logger)
}

func getFileNameList(large bool, fileStore FileStore, path string, ignoreList []string, encoder *encoding.Encoder, logger *slog.Logger) (fields []hotline.Field, err error) {
	// A file can be gone by the time it is looked at, most often because its upload finished and it
	// got its final name. Clients ask for a list just then, so read the folder again.
	for range 3 {
		fields, err = listFolder(large, fileStore, path, ignoreList, encoder, logger)
		if !errors.Is(err, os.ErrNotExist) {
			break
		}
	}
	return fields, err
}

// fileTypeAlias is the type of an alias whose item is gone. A live alias has its item's type.
const fileTypeAlias = "alis"

// isDeadAlias reports whether name is an alias whose item is gone.
func isDeadAlias(store FileStore, name string) bool {
	if _, err := store.ReadLink(name); err != nil {
		return false
	}
	_, err := store.Stat(name)
	return errors.Is(err, os.ErrNotExist)
}

// aliasTarget returns the item that the alias at name leads to. ok is false if name is no alias,
// or one that leads nowhere, or one that the reader of store may not read. The item is where the
// alias leads, which may be where that reader could not go by another path: it is read from
// wholeStore(store).
func aliasTarget(store FileStore, name string) (target string, ok bool) {
	if _, err := store.ReadLink(name); err != nil {
		return "", false
	}
	if _, err := store.Stat(name); err != nil {
		return "", false
	}
	resolver, ok := wholeStore(store).(pathResolver)
	if !ok {
		return "", false
	}
	target, err := resolver.resolvePath(name)
	if err != nil || target == filepath.Clean(name) {
		return "", false
	}
	return target, true
}

// A nameLister is a store that can tell the names of the items in a folder without looking at
// each item, as ReadDir may.
type nameLister interface {
	readNames(name string) ([]string, error)
}

// itemNames returns the names of the items in the folder at name, in no order.
func itemNames(store FileStore, name string) ([]string, error) {
	if lister, ok := store.(nameLister); ok {
		return lister.readNames(name)
	}
	entries, err := store.ReadDir(name)
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	return names, err
}

// listedItemCount counts immediate children, unlike the recursive transfer
// count. Only a classic peer needs sizes here to exclude oversized files.
func listedItemCount(store FileStore, dir string, ignore []string, large bool) (uint64, error) {
	var count uint64
	if large {
		names, err := itemNames(store, dir)
		if err != nil {
			return 0, err
		}
		for _, name := range names {
			if !ignoreFile(name, ignore) {
				count++
			}
		}
		return count, nil
	}
	entries, err := store.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	listed := newListedFolder(store, dir, entries)
	for _, entry := range entries {
		if ignoreFile(entry.Name(), ignore) {
			continue
		}
		if listed.oversized(entry) {
			continue
		}
		count++
	}
	return count, nil
}

// oversized determines whether a child must be left out of a classic count.
func (listed *listedFolder) oversized(entry fs.DirEntry) bool {
	if entry.IsDir() {
		return false
	}
	path := filepath.Join(listed.dir, entry.Name())
	info, err := listed.Stat(path)
	return err == nil && !info.IsDir() && itemSize(listed, path, info, listed.FileStore, entry.Type()&fs.ModeSymlink != 0) > math.MaxUint32
}

// itemSize includes the resource fork but excludes its stored Finder information.
func itemSize(store FileStore, path string, info fs.FileInfo, access FileStore, alias bool) uint64 {
	if alias {
		if original, ok := aliasTarget(access, path); ok {
			store, path = wholeStore(access), original
		}
	}
	size := uint64(info.Size())
	if side, err := store.Stat(filepath.Join(filepath.Dir(path), rsrcForkNamePrefix+filepath.Base(path))); err == nil {
		size += uint64(side.Size())
	}
	return size
}

// listedFolder is a store for describing the files of one folder, whose list it has. What the
// list tells is not asked of the store again: whether a file has a partial upload, a resource
// fork or stored information beside it, and how large each is. A file list would otherwise ask
// the store several times about every file, each time by a path from the file root.
type listedFolder struct {
	FileStore
	dir     string
	entries map[string]fs.DirEntry
	folded  map[string]struct{} // every name in entries as foldName gives it
	infos   map[string]fs.FileInfo
}

func newListedFolder(store FileStore, dir string, entries []fs.DirEntry) *listedFolder {
	l := &listedFolder{
		FileStore: store,
		dir:       filepath.Clean(dir),
		entries:   make(map[string]fs.DirEntry, len(entries)),
		folded:    make(map[string]struct{}, len(entries)),
		infos:     make(map[string]fs.FileInfo),
	}
	for _, entry := range entries {
		l.entries[entry.Name()] = entry
		l.folded[foldName(entry.Name())] = struct{}{}
	}
	return l
}

// Stat answers from the folder's list for an item of the folder that is no alias, and asks the
// store about any other.
func (l *listedFolder) Stat(name string) (fs.FileInfo, error) {
	if filepath.Dir(name) != l.dir {
		return l.FileStore.Stat(name)
	}
	base := filepath.Base(name)
	if info, ok := l.infos[base]; ok {
		return info, nil
	}
	entry, ok := l.entries[base]
	if !ok {
		if _, ok := l.folded[foldName(base)]; ok {
			// The folder has a name that the filesystem may take for this one.
			return l.FileStore.Stat(name)
		}
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	if entry.Type()&fs.ModeSymlink != 0 {
		return l.FileStore.Stat(name)
	}
	info, err := entry.Info()
	if err != nil || info.Mode()&fs.ModeSymlink != 0 {
		return l.FileStore.Stat(name)
	}
	l.infos[base] = info
	return info, nil
}

// describeFile shares the type, creator and whole fork size between
// directory listings and searches, before clamping the 32-bit listing size.
func (listed *listedFolder) describeFile(fnwi *hotline.FileNameWithInfo, fileInfo fs.FileInfo, logger *slog.Logger) (uint64, error) {
	var size uint64
	// One bad file must not hide the others, so list what is known about it.
	hlFile, err := NewFile(listed, filepath.Join(listed.dir, fileInfo.Name()), 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrDropBoxAccess) {
		return 0, fmt.Errorf("NewFile: %w", err)
	}
	if err != nil {
		ft := fileTypeFromInfo(fileInfo)
		size, fnwi.Type, fnwi.Creator = uint64(fileInfo.Size()), ft.TypeCode, ft.CreatorCode
	} else {
		size = hlFile.wholeSize()
		fnwi.Type = hlFile.Ffo.Info.TypeSignature
		fnwi.Creator = hlFile.Ffo.Info.CreatorSignature
		err = hlFile.infoErr
	}
	if err != nil {
		logger.Warn("listing file without its stored details", "path", listed.dir, "name", fileInfo.Name(), "err", err)
	}
	return size, nil
}

func readFileNameList(fileStore FileStore, path string, ignoreList []string, encoder *encoding.Encoder, logger *slog.Logger) (fields []hotline.Field, err error) {
	return listFolder(false, fileStore, path, ignoreList, encoder, logger)
}

func listFolder(large bool, fileStore FileStore, path string, ignoreList []string, encoder *encoding.Encoder, logger *slog.Logger) (fields []hotline.Field, err error) {
	files, err := fileStore.ReadDir(path)
	if err != nil {
		return fields, fmt.Errorf("error reading path: %s: %w", path, err)
	}
	listed := newListedFolder(fileStore, path, files)

	for _, file := range files {
		var fnwi hotline.FileNameWithInfo
		var size uint64

		if ignoreFile(file.Name(), ignoreList) {
			continue
		}

		fileInfo, err := file.Info()
		if err != nil {
			return fields, fmt.Errorf("error getting file info: %s: %w", file.Name(), err)
		}
		if fileInfo.Mode()&os.ModeSymlink == 0 {
			listed.infos[file.Name()] = fileInfo
		}

		// An alias to a folder that is named as a Drop Box is one, and an upload destination.
		// Only its name and folder type are told, without reading the folder it leads to.
		if fileInfo.Mode()&os.ModeSymlink != 0 {
			target, err := fileStore.Stat(filepath.Join(path, file.Name()))
			switch {
			case errors.Is(err, errDropBoxDirectory):
				fnwi.Type = fileTypeFLDR
			case errors.Is(err, ErrDropBoxAccess):
				continue // not for this client to see
			case errors.Is(err, os.ErrNotExist):
				// An alias that leads nowhere is listed as one, as the original servers list it,
				// so that it can be seen and deleted.
				fnwi.Type = fileTypeAlias
			case err != nil:
				return fields, err
			case target.IsDir():
				fileInfo = target
			default:
				size = uint64(target.Size())
				ft := hotline.FileTypeFromFilename(target.Name())
				fnwi.Type, fnwi.Creator = ft.TypeCode, ft.CreatorCode
				// As on the original servers, an alias of a file has its original's type, creator
				// and size.
				if original, ok := aliasTarget(fileStore, filepath.Join(path, file.Name())); ok {
					if hlFile, err := NewFile(wholeStore(fileStore), original, 0); err == nil && hlFile.infoErr == nil {
						size = hlFile.wholeSize()
						fnwi.Type, fnwi.Creator = hlFile.Ffo.Info.TypeSignature, hlFile.Ffo.Info.CreatorSignature
					}
				}
			}
		}
		if fileInfo.IsDir() {
			size, err = listedItemCount(fileStore, filepath.Join(path, file.Name()), ignoreList, large)
			if err != nil && !errors.Is(err, ErrDropBoxAccess) {
				return nil, fmt.Errorf("readDir: %w", err)
			}
			fnwi.Type = fileTypeFLDR // and no creator
		} else if fileInfo.Mode()&os.ModeSymlink == 0 {
			if !large && fileInfo.Size() > math.MaxUint32 {
				continue
			}

			size, err = listed.describeFile(&fnwi, fileInfo, logger)
			if err != nil {
				return nil, err
			}
		}

		strippedName := strings.TrimSuffix(file.Name(), IncompleteFileSuffix)
		encodedName, err := encoder.String(toClientName(strippedName))
		if err != nil {
			// Clients can only ask for the composed form of the name, which does not find the file
			// on every filesystem.
			encodedName, err = encodeName(encoder, strippedName)
			if _, statErr := fileStore.Stat(filepath.Join(path, norm.NFC.String(file.Name()))); errors.Is(statErr, os.ErrNotExist) {
				err = errors.Join(err, statErr)
			}
		}
		if err != nil {
			logger.Warn("skipping file with unencodable name", "name", file.Name(), "err", err)
			continue
		}

		if !large && size > math.MaxUint32 {
			continue
		}
		fnwi.Size = uint32(min(size, math.MaxUint32))
		fnwi.Name = []byte(encodedName)

		b, err := fnwi.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("error io.ReadAll: %w", err)
		}
		fields = append(fields, hotline.NewField(hotline.FieldFileNameWithInfo, b))
		if large {
			fields = append(fields, hotline.NewSizeField(hotline.FieldFileSize64, size))
		}
	}

	return fields, nil
}

// folderDownloadRoot returns the path to walk for a download of the folder at name, which may
// be an alias. The store's own walk does not follow an alias, so the alias chain is resolved
// first. A restricted store walks from the path that the client asked for, whose names are what
// its rules go by.
func folderDownloadRoot(store FileStore, name string) (string, error) {
	name = filepath.Clean(name)
	switch s := store.(type) {
	case restrictedStore:
		return s.readPath(name, true)
	case pathResolver:
		return s.resolvePath(name)
	default:
		return name, nil
	}
}

// folderIndex holds the entries of one R2 walk. Only metadata is cached.
type folderIndex struct {
	FileStore
	paths []string
	infos map[string]fs.FileInfo
}

func (s *folderIndex) Stat(name string) (fs.FileInfo, error) {
	if info, ok := s.infos[name]; ok {
		return info, nil
	}
	return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
}

// walkFolderDownload visits the items sent in a folder download. Resource forks
// contribute to the byte total but never get their own item headers.
func walkFolderDownload(store FileStore, root string, large bool, visit func(FileStore, string, fs.FileInfo, uint64) error) error {
	visitItem := func(path string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		// A visible alias can resolve to a dot directory. Only prune below the root.
		if path == root {
			return nil
		}
		if strings.HasPrefix(info.Name(), ".") {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		var size uint64
		if !info.IsDir() {
			alias := info.Mode()&fs.ModeSymlink != 0
			if alias {
				if target, err := store.Stat(path); err == nil && !target.IsDir() {
					info = target
				}
			}
			size = itemSize(store, path, info, store, alias)
			if !large && size > math.MaxUint32 {
				return nil
			}
		}
		return visit(store, path, info, size)
	}
	walk := store.Walk
	if _, ok := wholeStore(store).(*R2FileStore); ok {
		// R2 has already listed every visible object, including sidecars.
		// Keep that snapshot only for this walk, never across queue waits.
		index := &folderIndex{FileStore: store, infos: make(map[string]fs.FileInfo)}
		if err := walk(root, func(p string, fi fs.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if p != root && fi.IsDir() && strings.HasPrefix(fi.Name(), ".") {
				return filepath.SkipDir
			}
			index.infos[p] = fi
			index.paths = append(index.paths, p)
			return nil
		}); err != nil {
			return err
		}
		store = index
		for _, p := range index.paths {
			if err := visitItem(p, index.infos[p], nil); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root, visitItem)
}

// folderTotals uses the same walk and visibility rules as the data connection.
func folderTotals(store FileStore, path string, large bool) (size, count uint64, err error) {
	root, err := folderDownloadRoot(store, path)
	if err != nil {
		return 0, 0, err
	}
	err = walkFolderDownload(store, root, large, func(_ FileStore, _ string, _ fs.FileInfo, bytes uint64) error {
		if bytes > math.MaxInt64-size {
			return errors.New("folder exceeds transfer limit")
		}
		size += bytes
		count++
		return nil
	})
	return
}

// CalcTotalSize returns the classic, four-byte total for a folder download.
func CalcTotalSize(store FileStore, path string) ([]byte, error) {
	n, _, err := folderTotals(store, path, false)
	if err != nil {
		return nil, err
	}
	return be32(uint32(min(n, math.MaxUint32))), nil
}

// CalcItemCount returns the classic two-byte count for a folder download.
func CalcItemCount(store FileStore, path string) ([]byte, error) {
	_, n, err := folderTotals(store, path, false)
	if err != nil {
		return nil, err
	}
	return binary.BigEndian.AppendUint16(nil, uint16(min(n, math.MaxUint16))), nil
}

func ignoreFile(fileName string, ignoreList []string) bool {
	// skip files that match any regular expression present in the IgnoreFiles list
	matchIgnoreFilter := 0
	for _, pattern := range ignoreList {
		if match, _ := regexp.MatchString(pattern, fileName); match {
			matchIgnoreFilter += 1
		}
	}
	return matchIgnoreFilter > 0
}
