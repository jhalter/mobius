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
	// A file can be gone by the time it is looked at, most often because its upload finished and it
	// got its final name. Clients ask for a list just then, so read the folder again.
	for range 3 {
		fields, err = readFileNameList(fileStore, path, ignoreList, encoder, logger)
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

func readFileNameList(fileStore FileStore, path string, ignoreList []string, encoder *encoding.Encoder, logger *slog.Logger) (fields []hotline.Field, err error) {
	files, err := fileStore.ReadDir(path)
	if err != nil {
		return fields, fmt.Errorf("error reading path: %s: %w", path, err)
	}
	listed := newListedFolder(fileStore, path, files)

	for _, file := range files {
		var fnwi hotline.FileNameWithInfo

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
				fnwi.Size = uint32(target.Size())
				ft := hotline.FileTypeFromFilename(target.Name())
				fnwi.Type, fnwi.Creator = ft.TypeCode, ft.CreatorCode
				// As on the original servers, an alias of a file has its original's type, creator
				// and size.
				if original, ok := aliasTarget(fileStore, filepath.Join(path, file.Name())); ok {
					if hlFile, err := NewFile(wholeStore(fileStore), original, 0); err == nil && hlFile.infoErr == nil {
						fnwi.Size = hlFile.TotalSize()
						fnwi.Type, fnwi.Creator = hlFile.Ffo.Info.TypeSignature, hlFile.Ffo.Info.CreatorSignature
					}
				}
			}
		}
		if fileInfo.IsDir() {
			names, err := itemNames(fileStore, filepath.Join(path, file.Name()))
			// Keep upload destinations visible without disclosing their contents.
			if err != nil && !errors.Is(err, ErrDropBoxAccess) {
				return fields, fmt.Errorf("readDir: %w", err)
			}

			var c uint32
			for _, name := range names {
				if !ignoreFile(name, ignoreList) {
					c += 1
				}
			}

			fnwi.Size = c
			fnwi.Type = fileTypeFLDR // and no creator
		} else if fileInfo.Mode()&os.ModeSymlink == 0 {
			// the Hotline protocol does not support file sizes > 4GiB due to the 4 byte field size, so skip them
			if fileInfo.Size() > math.MaxUint32 {
				continue
			}

			// One bad file must not hide the others, so list what is known about it.
			hlFile, err := NewFile(listed, filepath.Join(path, file.Name()), 0)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrDropBoxAccess) {
				return nil, fmt.Errorf("NewFile: %w", err)
			}
			if err != nil {
				ft := fileTypeFromInfo(fileInfo)
				fnwi.Size, fnwi.Type, fnwi.Creator = uint32(fileInfo.Size()), ft.TypeCode, ft.CreatorCode
			} else {
				fnwi.Size = hlFile.TotalSize()
				fnwi.Type = hlFile.Ffo.Info.TypeSignature
				fnwi.Creator = hlFile.Ffo.Info.CreatorSignature
				err = hlFile.infoErr
			}
			if err != nil {
				logger.Warn("listing file without its stored details", "path", path, "name", file.Name(), "err", err)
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

		fnwi.Name = []byte(encodedName)

		b, err := fnwi.MarshalBinary()
		if err != nil {
			return nil, fmt.Errorf("error io.ReadAll: %w", err)
		}
		fields = append(fields, hotline.NewField(hotline.FieldFileNameWithInfo, b))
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

// walkFolderDownload visits the items sent in a folder download. Resource forks
// contribute to the byte total but never get their own item headers.
func walkFolderDownload(store FileStore, root string, includeResourceForks bool, visit func(string, fs.FileInfo) error) error {
	return store.Walk(root, func(path string, info fs.FileInfo, err error) error {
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
			if !includeResourceForks || !strings.HasPrefix(info.Name(), rsrcForkNamePrefix) {
				return nil
			}
		}
		return visit(path, info)
	})
}

// CalcTotalSize adds up the sizes of the data and resource forks in a folder
// download, as Hotline Server 1.9.1 does.
func CalcTotalSize(fileStore FileStore, filePath string) ([]byte, error) {
	var totalSize uint32
	root, err := folderDownloadRoot(fileStore, filePath)
	if err != nil {
		return nil, err
	}
	err = walkFolderDownload(fileStore, root, true, func(_ string, info fs.FileInfo) error {
		if !info.IsDir() {
			totalSize += uint32(info.Size())
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	bs := make([]byte, 4)
	binary.BigEndian.PutUint32(bs, totalSize)

	return bs, nil
}

// CalcItemCount counts the file and folder headers in a folder download.
func CalcItemCount(fileStore FileStore, filePath string) ([]byte, error) {
	var itemCount uint16

	root, err := folderDownloadRoot(fileStore, filePath)
	if err != nil {
		return nil, err
	}
	err = walkFolderDownload(fileStore, root, false, func(string, fs.FileInfo) error {
		itemCount++
		return nil
	})
	if err != nil {
		return nil, err
	}

	bs := make([]byte, 2)
	binary.BigEndian.PutUint16(bs, itemCount)

	return bs, nil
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
