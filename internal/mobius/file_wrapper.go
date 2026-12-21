package mobius

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/jhalter/go-hotline"
)

const (
	IncompleteFileSuffix = ".incomplete"
	InfoForkNameTemplate = ".info_%s" // template string for info fork filenames
	RsrcForkNameTemplate = ".rsrc_%s" // template string for resource fork filenames
)

// File encapsulates the data, info, and resource forks of a Hotline file and provides methods to manage the files.
type File struct {
	fs             FileStore
	Name           string // Name of the file
	path           string // path to file directory
	dataPath       string // path to the file data fork
	dataOffset     int64
	rsrcPath       string // path to the file resource fork
	infoPath       string // path to the file information fork
	incompletePath string // path to partially transferred temp file
	Ffo            *hotline.FlattenedFileObject
}

func NewFile(fs FileStore, path string, dataOffset int64) (*File, error) {
	dir := filepath.Dir(path)
	fName := filepath.Base(path)
	f := File{
		fs:             fs,
		Name:           fName,
		path:           dir,
		dataPath:       path,
		dataOffset:     dataOffset,
		rsrcPath:       filepath.Join(dir, fmt.Sprintf(RsrcForkNameTemplate, fName)),
		infoPath:       filepath.Join(dir, fmt.Sprintf(InfoForkNameTemplate, fName)),
		incompletePath: filepath.Join(dir, fName+IncompleteFileSuffix),
		Ffo:            &hotline.FlattenedFileObject{},
	}

	var err error
	f.Ffo, err = f.flattenedFileObject()
	if err != nil {
		return nil, err
	}

	return &f, nil
}

func (f *File) TotalSize() []byte {
	var s int64
	size := make([]byte, 4)

	info, err := f.fs.Stat(f.dataPath)
	if err == nil {
		s += info.Size() - f.dataOffset
	}

	info, err = f.fs.Stat(f.rsrcPath)
	if err == nil {
		s += info.Size()
	}

	binary.BigEndian.PutUint32(size, uint32(s))

	return size
}

func (f *File) rsrcForkSize() (s [4]byte) {
	info, err := f.fs.Stat(f.rsrcPath)
	if err != nil {
		return s
	}

	binary.BigEndian.PutUint32(s[:], uint32(info.Size()))
	return s
}

func (f *File) rsrcForkHeader() hotline.FlatFileForkHeader {
	return hotline.FlatFileForkHeader{
		ForkType: hotline.ForkTypeMACR,
		DataSize: f.rsrcForkSize(),
	}
}

func (f *File) incompleteDataName() string {
	return f.Name + IncompleteFileSuffix
}

func (f *File) rsrcForkName() string {
	return fmt.Sprintf(RsrcForkNameTemplate, f.Name)
}

func (f *File) infoForkName() string {
	return fmt.Sprintf(InfoForkNameTemplate, f.Name)
}

func (f *File) rsrcForkWriter() (io.WriteCloser, error) {
	file, err := f.fs.OpenFile(f.rsrcPath, os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil, err
	}

	return file, nil
}

func (f *File) InfoForkWriter() (io.WriteCloser, error) {
	file, err := f.fs.OpenFile(f.infoPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return nil, err
	}

	return file, nil
}

func (f *File) incFileWriter() (io.WriteCloser, error) {
	file, err := f.fs.OpenFile(f.incompletePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return nil, err
	}

	return file, nil
}

func (f *File) dataForkReader() (io.Reader, error) {
	if _, err := f.fs.Stat(f.dataPath); err == nil {
		return f.fs.Open(f.dataPath)
	}

	return f.fs.Open(f.incompletePath)
}

func (f *File) rsrcForkFile() (io.ReadCloser, error) {
	return f.fs.Open(f.rsrcPath)
}

func (f *File) DataFile() (os.FileInfo, error) {
	if fi, err := f.fs.Stat(f.dataPath); err == nil {
		return fi, nil
	}
	if fi, err := f.fs.Stat(f.incompletePath); err == nil {
		return fi, nil
	}

	return nil, errors.New("file or directory not found")
}

// Move a file and its associated meta files to newPath.
// Meta files include:
// * Partially uploaded file ending with .incomplete
// * Resource fork starting with .rsrc_
// * Info fork starting with .info
// During Move of the meta files, os.ErrNotExist is ignored as these files may legitimately not exist.
func (f *File) Move(newPath string) error {
	err := f.fs.Rename(f.dataPath, filepath.Join(newPath, f.Name))
	if err != nil {
		return err
	}

	err = f.fs.Rename(f.incompletePath, filepath.Join(newPath, f.incompleteDataName()))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	err = f.fs.Rename(f.rsrcPath, filepath.Join(newPath, f.rsrcForkName()))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	err = f.fs.Rename(f.infoPath, filepath.Join(newPath, f.infoForkName()))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

// Delete a file and its associated metadata files if they exist
func (f *File) Delete() error {
	err := f.fs.RemoveAll(f.dataPath)
	if err != nil {
		return err
	}

	err = f.fs.Remove(f.incompletePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	err = f.fs.Remove(f.rsrcPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	err = f.fs.Remove(f.infoPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

func (f *File) flattenedFileObject() (*hotline.FlattenedFileObject, error) {
	dataSize := make([]byte, 4)
	var mTime hotline.Time

	ft := hotline.DefaultFileType

	fileInfo, err := f.fs.Stat(f.dataPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if errors.Is(err, fs.ErrNotExist) {
		fileInfo, err = f.fs.Stat(f.incompletePath)
		if errors.Is(err, ErrDropBoxAccess) {
			return nil, err
		}
		if err == nil {
			mTime = hotline.NewTime(fileInfo.ModTime())
			binary.BigEndian.PutUint32(dataSize, uint32(fileInfo.Size()-f.dataOffset))
			ft, _ = fileTypeFromInfo(fileInfo)
		}
	} else {
		mTime = hotline.NewTime(fileInfo.ModTime())
		binary.BigEndian.PutUint32(dataSize, uint32(fileInfo.Size()-f.dataOffset))
		ft, _ = fileTypeFromInfo(fileInfo)
	}

	f.Ffo.FlatFileHeader = hotline.FlatFileHeader{
		Format:    hotline.FormatFILP,
		Version:   [2]byte{0, 1},
		ForkCount: [2]byte{0, 2},
	}

	// An empty info fork file counts as none: an upload that stops before its info fork arrives
	// leaves one behind, and the file must stay listable and retryable.
	var infoFork []byte
	if _, err := f.fs.Stat(f.infoPath); err == nil {
		infoFork, err = f.fs.ReadFile(f.infoPath)
		if err != nil {
			return nil, err
		}
	}
	if len(infoFork) > 0 {
		f.Ffo.FlatFileHeader.ForkCount[1] = 3

		err = f.Ffo.FlatFileInformationFork.UnmarshalBinary(infoFork)
		if err != nil {
			return nil, fmt.Errorf("error copying FlatFileInformationFork: %w", err)
		}
	} else {
		f.Ffo.FlatFileInformationFork = hotline.FlatFileInformationFork{
			Platform:         hotline.PlatformAMAC, // TODO: Remove hardcode to support "MWIN" Platform (maybe?)
			TypeSignature:    [4]byte([]byte(ft.TypeCode)),
			CreatorSignature: [4]byte([]byte(ft.CreatorCode)),
			PlatformFlags:    [4]byte{0, 0, 1, 0}, // TODO: What is this?
			CreateDate:       mTime,               // some filesystems don't support createTime
			ModifyDate:       mTime,
			Name:             []byte(f.Name),
			Comment:          []byte{},
		}

		ns := make([]byte, 2)
		binary.BigEndian.PutUint16(ns, uint16(len(f.Name)))
		f.Ffo.FlatFileInformationFork.NameSize = [2]byte(ns[:])
	}

	f.Ffo.FlatFileInformationForkHeader = hotline.FlatFileForkHeader{
		ForkType: hotline.ForkTypeINFO,
		DataSize: f.Ffo.FlatFileInformationFork.Size(),
	}

	f.Ffo.FlatFileDataForkHeader = hotline.FlatFileForkHeader{
		ForkType: hotline.ForkTypeDATA,
		DataSize: [4]byte{dataSize[0], dataSize[1], dataSize[2], dataSize[3]},
	}
	f.Ffo.FlatFileResForkHeader = f.rsrcForkHeader()

	return f.Ffo, nil
}
