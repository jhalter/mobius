package mobius

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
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

// TotalSize returns the number of bytes left to send of the data and resource forks, for file
// lists and file info. A size that does not fit in 32 bits is given as the largest that does.
func (f *File) TotalSize() uint32 {
	var s int64

	info, err := f.fs.Stat(f.dataPath)
	if err == nil {
		s += info.Size() - f.dataOffset
	}

	info, err = f.fs.Stat(f.rsrcPath)
	if err == nil {
		s += info.Size()
	}

	return uint32(min(s, math.MaxUint32))
}

// rsrcForkSize returns the size of f's resource fork, 0 if it has none.
func (f *File) rsrcForkSize() (uint32, error) {
	info, err := f.fs.Stat(f.rsrcPath)
	if err != nil {
		return 0, nil
	}
	if info.Size() > math.MaxUint32 {
		return 0, fmt.Errorf("%w: resource fork of %d bytes", ErrForkTooLarge, info.Size())
	}
	return uint32(info.Size()), nil
}

func (f *File) rsrcForkHeader() (hotline.FlatFileForkHeader, error) {
	size, err := f.rsrcForkSize()
	return hotline.FlatFileForkHeader{ForkType: hotline.ForkTypeMACR, DataSize: size}, err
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

func (f *File) dataForkReader() (io.ReadCloser, error) {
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

// ErrResumeOffset reports a resume offset outside the file being resumed.
var ErrResumeOffset = errors.New("resume offset is outside the file")

// ErrFileChanged reports a file that changed between a download's request and its transfer.
var ErrFileChanged = errors.New("file changed since the download was requested")

// ErrForkTooLarge reports a fork too large for the 32 bits a transfer gives its size.
var ErrForkTooLarge = errors.New("fork is too large to send")

// dataLeft returns how many bytes of a data fork of size bytes are left to send after f's data
// offset.
func (f *File) dataLeft(size int64) (uint32, error) {
	if f.dataOffset < 0 || f.dataOffset > size {
		return 0, fmt.Errorf("%w: offset %d, data fork %d bytes", ErrResumeOffset, f.dataOffset, size)
	}
	if size-f.dataOffset > math.MaxUint32 {
		return 0, fmt.Errorf("%w: data fork of %d bytes", ErrForkTooLarge, size-f.dataOffset)
	}
	return uint32(size - f.dataOffset), nil
}

// prepareDownload sets the fork count a download of f announces. A fresh download sends the
// resource fork header and resource fork after the data fork, as Hotline Server 1.9 does, so it
// announces 3 forks. A resume sends the rest of the data fork only, so it announces 2.
func (f *File) prepareDownload(resume bool) {
	if resume {
		f.Ffo.ForkCount = 2
	} else {
		f.Ffo.ForkCount = 3
	}
}

func (f *File) flattenedFileObject() (*hotline.FlattenedFileObject, error) {
	var dataSize uint32
	var mTime hotline.FileTime

	ft := hotline.FileTypeFromFilename("") // a text file, until the file is found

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
			mTime = hotline.NewFileTime(fileInfo.ModTime())
			if dataSize, err = f.dataLeft(fileInfo.Size()); err != nil {
				return nil, err
			}
			ft, _ = fileTypeFromInfo(fileInfo)
		}
	} else {
		mTime = hotline.NewFileTime(fileInfo.ModTime())
		if dataSize, err = f.dataLeft(fileInfo.Size()); err != nil {
			return nil, err
		}
		ft, _ = fileTypeFromInfo(fileInfo)
	}

	f.Ffo.ForkCount = 2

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
		f.Ffo.ForkCount = 3

		err = f.Ffo.FlatFileInformationFork.UnmarshalBinary(infoFork)
		if err != nil {
			return nil, fmt.Errorf("error copying FlatFileInformationFork: %w", err)
		}
	} else {
		f.Ffo.FlatFileInformationFork = hotline.FlatFileInformationFork{
			Platform:         hotline.PlatformAMAC, // TODO: Remove hardcode to support "MWIN" Platform (maybe?)
			TypeSignature:    ft.TypeCode,
			CreatorSignature: ft.CreatorCode,
			PlatformFlags:    0x00000100, // TODO: What is this?
			CreateDate:       mTime,      // some filesystems don't support createTime
			ModifyDate:       mTime,
			Name:             []byte(f.Name),
			Comment:          []byte{},
		}
	}

	f.Ffo.FlatFileDataForkHeader = hotline.FlatFileForkHeader{
		ForkType: hotline.ForkTypeDATA,
		DataSize: dataSize,
	}
	if f.Ffo.FlatFileResForkHeader, err = f.rsrcForkHeader(); err != nil {
		return nil, err
	}

	return f.Ffo, nil
}
