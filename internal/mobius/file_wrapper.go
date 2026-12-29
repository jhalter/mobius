package mobius

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"

	"github.com/jhalter/hotline"
	"golang.org/x/text/encoding"
)

const (
	IncompleteFileSuffix = ".incomplete"
	InfoForkNameTemplate = infoForkNamePrefix + "%s" // template string for info fork filenames
	RsrcForkNameTemplate = rsrcForkNamePrefix + "%s" // template string for resource fork filenames

	infoForkNamePrefix = ".info_"
	rsrcForkNamePrefix = ".rsrc_"
)

// File encapsulates the data, info, and resource forks of a Hotline file and provides methods to manage the files.
type File struct {
	fs             FileStore
	Name           string // Name of the file
	path           string // path to file directory
	dataPath       string // path to the file data fork
	dataOffset     int64
	dataSize       int64 // remaining fork sizes before encoding for this peer
	rsrcSize       int64
	rsrcPath       string // path to the file resource fork
	rsrcOffset     int64
	infoPath       string // path to the file information fork
	incompletePath string // path to partially transferred temp file
	Ffo            *hotline.FlattenedFileObject
	infoErr        error // why the stored information fork was not used, if it is damaged
}

// newDownloadFile opens the file at path to send it to a client. It fails if there is no such file,
// or if it is a folder.
//
// It applies resume entries by fork type. The information fork is always sent in full, and a
// missing entry means the client has none of that fork.
func newDownloadFile(fs FileStore, path string, resume *hotline.FileResumeData, encoder *encoding.Encoder) (*File, error) {
	return openDownload(fs, path, resume, nil, encoder)
}

func openDownload(fs FileStore, path string, resume *hotline.FileResumeData, offset *int64, encoder *encoding.Encoder) (*File, error) {
	var dataOffset, rsrcOffset int64
	if resume != nil {
		for _, entry := range resume.Forks {
			switch entry.Fork {
			case hotline.ForkTypeDATA:
				dataOffset = int64(entry.Offset)
			case hotline.ForkTypeMACR:
				rsrcOffset = int64(entry.Offset)
			}
		}
	}
	if offset != nil {
		dataOffset = *offset
	}
	// Resolve only an alias that this session may read. Its forks live
	// beside the target, but its public name goes in the information fork.
	name := filepath.Base(path)
	if _, ok := wholeStore(fs).(pathResolver); ok {
		if original, ok := aliasTarget(fs, path); ok {
			fs, path = wholeStore(fs), original
		}
	}
	f, err := newFile(fs, path, dataOffset, rsrcOffset)
	if err != nil {
		return nil, err
	}
	info, err := f.DataFile()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s is a folder", f.Name)
	}
	f.markIncomplete()
	// The information fork can carry any name that an uploader chose. Send the one that the file is
	// listed by, which is safe for clients to save it under.
	f.Ffo.Info.Name = []byte(encodeNameLossy(encoder, name))
	return f, nil
}

// markIncomplete gives a file whose upload has not finished the type of a partial file, as file
// lists do, in place of the type that its uploader gave it. It is for describing the file to a
// client: saved with the file, the type would outlive the upload.
func (f *File) markIncomplete() {
	if _, err := f.fs.Stat(f.dataPath); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	if _, err := f.fs.Stat(f.incompletePath); err != nil {
		return
	}
	ft := hotline.FileTypeFromFilename(IncompleteFileSuffix)
	f.Ffo.Info.TypeSignature, f.Ffo.Info.CreatorSignature = ft.TypeCode, ft.CreatorCode
}

// unmarkIncomplete gives a file whose upload has not finished the type that its name suggests, if
// it has no type of its own yet. It is for saving the file's information, which outlives the upload.
func (f *File) unmarkIncomplete() {
	partial := hotline.FileTypeFromFilename(IncompleteFileSuffix)
	if f.Ffo.Info.TypeSignature != partial.TypeCode {
		return
	}
	ft := hotline.FileTypeFromFilename(f.Name)
	f.Ffo.Info.TypeSignature, f.Ffo.Info.CreatorSignature = ft.TypeCode, ft.CreatorCode
}

func NewFile(fs FileStore, path string, dataOffset int64) (*File, error) {
	return newFile(fs, path, dataOffset, 0)
}

func newFile(fs FileStore, path string, dataOffset, rsrcOffset int64) (*File, error) {
	dir := filepath.Dir(path)
	fName := filepath.Base(path)
	f := File{
		fs:             fs,
		Name:           fName,
		path:           dir,
		dataPath:       path,
		dataOffset:     dataOffset,
		rsrcOffset:     rsrcOffset,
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

// TotalSize returns the remaining bytes of both forks in the classic field.
// Use the same file snapshot as the 64-bit companion.
func (f *File) TotalSize() uint32 {
	return uint32(min(uint64(f.dataSize)+uint64(f.rsrcSize), math.MaxUint32))
}

// rsrcForkSize returns the size of f's resource fork, 0 if it has none.
func (f *File) rsrcForkSize() int64 {
	info, err := f.fs.Stat(f.rsrcPath)
	if err != nil {
		return 0
	}
	return info.Size()
}

// clamp32 returns n, or the largest 32-bit size if n is larger. A fork header holding the
// clamped size of a fork too large to send makes the file's TransferSize fail, with the headers
// counted, so every download, which computes that size, refuses such a fork if it would send it.
// Listing and managing the file need no such limit.
func clamp32(n int64) uint32 {
	return uint32(min(n, math.MaxUint32))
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

// rsrcForkWriter opens the resource fork for an upload that goes on from offset: to add to it if
// the client was told that offset bytes of it are here, and to write it anew otherwise.
func (f *File) rsrcForkWriter(offset int64) (io.WriteCloser, error) {
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if offset > 0 {
		if _, rewrites := f.fs.(forkRewriter); rewrites {
			return nil, fmt.Errorf("the store cannot add to a resource fork, but the upload goes on at %d: %s", offset, f.rsrcPath)
		}
		if size := f.rsrcForkSize(); size != offset {
			return nil, fmt.Errorf("resource fork is %d bytes, but the upload goes on at %d: %s", size, offset, f.rsrcPath)
		}
		flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	file, err := f.fs.OpenFile(f.rsrcPath, flags, 0644)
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

func (f *File) incFileWriter(resume bool) (io.WriteCloser, error) {
	flags := os.O_CREATE | os.O_TRUNC | os.O_WRONLY
	if resume {
		flags = os.O_APPEND | os.O_WRONLY
	}
	return f.fs.OpenFile(f.incompletePath, flags, 0644)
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
// A file whose upload has not finished has the partially uploaded file alone.
func (f *File) Move(newPath string) error {
	dataErr := f.fs.Rename(f.dataPath, filepath.Join(newPath, f.Name))
	if dataErr != nil && !errors.Is(dataErr, os.ErrNotExist) {
		return dataErr
	}

	err := f.fs.Rename(f.incompletePath, filepath.Join(newPath, f.incompleteDataName()))
	if err != nil && (dataErr != nil || !errors.Is(err, os.ErrNotExist)) {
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

// dataLeft returns how many bytes of a data fork of size bytes are left to send after f's data
// offset.
//
// As on the original servers, a client that says it has more of the fork than there is gets
// none of it: the offset is taken to be the fork's end.
func (f *File) dataLeft(size int64) (int64, error) {
	if f.dataOffset < 0 {
		return 0, fmt.Errorf("%w: offset %d, data fork %d bytes", ErrResumeOffset, f.dataOffset, size)
	}
	f.dataOffset = min(f.dataOffset, size)
	return size - f.dataOffset, nil
}

func (f *File) flattenedFileObject() (*hotline.FlattenedFileObject, error) {
	var dataSize int64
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
			ft = fileTypeFromInfo(fileInfo)
		}
	} else {
		mTime = hotline.NewFileTime(fileInfo.ModTime())
		if dataSize, err = f.dataLeft(fileInfo.Size()); err != nil {
			return nil, err
		}
		ft = fileTypeFromInfo(fileInfo)
	}

	// Hotline Server 1.9.1 includes the MACR header even on resume and even if it is empty.
	f.Ffo.ForkCount = 3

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
		if err := f.Ffo.Info.UnmarshalBinary(infoFork); err != nil {
			f.infoErr = fmt.Errorf("read information fork: %w", err)
		}
		// The original servers send platform flags of 0 with every file, whatever its uploader sent.
		f.Ffo.Info.PlatformFlags = 0
	}
	// A damaged info fork counts as none too. The file itself is fine.
	if len(infoFork) == 0 || f.infoErr != nil {
		f.Ffo.Info = hotline.InfoFork{
			Platform:         hotline.PlatformAMAC,
			TypeSignature:    ft.TypeCode,
			CreatorSignature: ft.CreatorCode,
			PlatformFlags:    0,     // as the original servers send it
			CreateDate:       mTime, // some filesystems don't support createTime
			ModifyDate:       mTime,
			Name:             []byte(f.Name),
			Comment:          []byte{},
		}
	}

	f.dataSize = dataSize
	f.Ffo.DataHeader = hotline.ForkHeader{
		ForkType: hotline.ForkTypeDATA,
		DataSize: clamp32(dataSize),
	}
	rsrcSize := f.rsrcForkSize()
	if f.rsrcOffset < 0 {
		return nil, fmt.Errorf("%w: offset %d, resource fork %d bytes", ErrResumeOffset, f.rsrcOffset, rsrcSize)
	}
	f.rsrcOffset = min(f.rsrcOffset, rsrcSize) // none of a fork that the client has more of
	f.rsrcSize = rsrcSize - f.rsrcOffset
	f.Ffo.ResourceHeader = hotline.ForkHeader{
		ForkType: hotline.ForkTypeMACR,
		DataSize: clamp32(rsrcSize - f.rsrcOffset),
	}

	return f.Ffo, nil
}

// wholeSize includes bytes already held by a resuming client.
func (f *File) wholeSize() uint64 {
	return uint64(f.dataSize+f.dataOffset) + uint64(f.rsrcSize+f.rsrcOffset)
}

// downloadSize prepares the fork headers for the same mode that sizes the reply.
// A preview sends just the remaining data, without headers or resource fork.
func (f *File) downloadSize(large, preview bool) (uint64, error) {
	if large {
		f.Ffo.DataHeader.SetLargeSize(uint64(f.dataSize))
		f.Ffo.ResourceHeader.SetLargeSize(uint64(f.rsrcSize))
		if preview {
			return uint64(f.dataSize), nil
		}
		return f.Ffo.LargeTransferSize()
	}
	size, err := f.Ffo.TransferSize()
	if preview && err == nil {
		size = f.Ffo.DataHeader.DataSize
	}
	return uint64(size), err
}
