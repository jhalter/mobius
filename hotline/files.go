package hotline

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/text/encoding"
)

func FileTypeFromFilename(filename string) fileType {
	fileExt := strings.ToLower(filepath.Ext(filename))
	ft, ok := fileTypes[fileExt]
	if ok {
		return ft
	}
	return defaultFileType
}

func fileTypeFromInfo(info fs.FileInfo) (ft fileType, err error) {
	if info.IsDir() {
		ft.CreatorCode = "n/a "
		ft.TypeCode = "fldr"
	} else {
		ft = FileTypeFromFilename(info.Name())
	}

	return ft, nil
}

const maxFileSize = 4294967296

func GetFileNameList(fileStore FileStore, path string, ignoreList []string, encoder *encoding.Encoder, logger *slog.Logger) (fields []Field, err error) {
	files, err := fileStore.ReadDir(path)
	if err != nil {
		return fields, fmt.Errorf("error reading path: %s: %w", path, err)
	}

	for _, file := range files {
		var fnwi FileNameWithInfo

		if ignoreFile(file.Name(), ignoreList) {
			continue
		}

		fileCreator := make([]byte, 4)

		fileInfo, err := file.Info()
		if err != nil {
			return fields, fmt.Errorf("error getting file info: %s: %w", file.Name(), err)
		}

		// A restricted directory alias is still an upload destination. Only
		// expose its name and folder type, without reading the target directory.
		if fileInfo.Mode()&os.ModeSymlink != 0 {
			target, err := fileStore.Stat(filepath.Join(path, file.Name()))
			switch {
			case errors.Is(err, errDropBoxDirectory):
				copy(fnwi.Type[:], "fldr")
			case errors.Is(err, os.ErrNotExist), errors.Is(err, ErrDropBoxAccess):
				continue
			case err != nil:
				return fields, err
			case target.IsDir():
				fileInfo = target
			default:
				binary.BigEndian.PutUint32(fnwi.FileSize[:], uint32(target.Size()))
				copy(fnwi.Type[:], FileTypeFromFilename(target.Name()).TypeCode)
				copy(fnwi.Creator[:], FileTypeFromFilename(target.Name()).CreatorCode)
			}
		}
		if fileInfo.IsDir() {
			dir, err := fileStore.ReadDir(filepath.Join(path, file.Name()))
			// Keep upload destinations visible without disclosing their contents.
			if err != nil && !errors.Is(err, ErrDropBoxAccess) {
				return fields, fmt.Errorf("readDir: %w", err)
			}

			var c uint32
			for _, f := range dir {
				if !ignoreFile(f.Name(), ignoreList) {
					c += 1
				}
			}

			binary.BigEndian.PutUint32(fnwi.FileSize[:], c)
			copy(fnwi.Type[:], "fldr")
			copy(fnwi.Creator[:], fileCreator)
		} else if fileInfo.Mode()&os.ModeSymlink == 0 {
			// the Hotline protocol does not support file sizes > 4GiB due to the 4 byte field size, so skip them
			if fileInfo.Size() > maxFileSize {
				continue
			}

			hlFile, err := NewFile(fileStore, path+"/"+file.Name(), 0)
			if err != nil {
				return nil, fmt.Errorf("NewFile: %w", err)
			}

			copy(fnwi.FileSize[:], hlFile.TotalSize())
			copy(fnwi.Type[:], hlFile.Ffo.FlatFileInformationFork.TypeSignature[:])
			copy(fnwi.Creator[:], hlFile.Ffo.FlatFileInformationFork.CreatorSignature[:])
		}

		strippedName := strings.ReplaceAll(file.Name(), ".incomplete", "")
		strippedName, err = encoder.String(strippedName)
		if err != nil {
			logger.Warn("skipping file with unencodable name", "name", file.Name(), "err", err)
			continue
		}

		nameSize := make([]byte, 2)
		binary.BigEndian.PutUint16(nameSize, uint16(len(strippedName)))
		copy(fnwi.NameSize[:], nameSize)

		fnwi.Name = []byte(strippedName)

		b, err := io.ReadAll(&fnwi)
		if err != nil {
			return nil, fmt.Errorf("error io.ReadAll: %w", err)
		}
		fields = append(fields, NewField(FieldFileNameWithInfo, b))
	}

	return fields, nil
}

// Resolve the whole alias chain before walking. Restricted reads must check
// the requested name as well as the final target, just like directory listings.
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

func CalcTotalSize(fileStore FileStore, filePath string) ([]byte, error) {
	var totalSize uint32
	root, err := folderDownloadRoot(fileStore, filePath)
	if err != nil {
		return nil, err
	}
	err = fileStore.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if info.IsDir() {
			return nil
		}

		totalSize += uint32(info.Size())

		return nil
	})
	if err != nil {
		return nil, err
	}

	bs := make([]byte, 4)
	binary.BigEndian.PutUint32(bs, totalSize)

	return bs, nil
}

// CalcItemCount recurses through a file path and counts the number of non-hidden files.
func CalcItemCount(fileStore FileStore, filePath string) ([]byte, error) {
	var itemCount uint16

	root, err := folderDownloadRoot(fileStore, filePath)
	if err != nil {
		return nil, err
	}
	err = fileStore.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		// The transfer never emits a header for the root, even when it is hidden.
		if path != root && !strings.HasPrefix(info.Name(), ".") {
			itemCount++
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	bs := make([]byte, 2)
	binary.BigEndian.PutUint16(bs, itemCount)

	return bs, nil
}

func EncodeFilePath(filePath string) []byte {
	pathSections := strings.Split(filePath, "/")
	pathItemCount := make([]byte, 2)
	binary.BigEndian.PutUint16(pathItemCount, uint16(len(pathSections)))

	bytes := pathItemCount

	for _, section := range pathSections {
		bytes = append(bytes, []byte{0, 0}...)

		pathStr := []byte(section)
		bytes = append(bytes, byte(len(pathStr)))
		bytes = append(bytes, pathStr...)
	}

	return bytes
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
