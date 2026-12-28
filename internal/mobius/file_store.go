package mobius

import (
	"io"
	"io/fs"
	"path/filepath"
)

// FileStore is the storage backend for the file library (the FileRoot that clients browse,
// upload, and download). It is deliberately expressed in terms of io/fs interface types rather
// than *os.File so that non-filesystem backends (e.g. an object store such as S3/R2) can
// implement it. OSFileStore is the default, filesystem-backed implementation.
//
// Symlink/ReadLink exist only to support Hotline aliases and have no analog on object stores;
// such backends may return errors.ErrUnsupported, and callers degrade gracefully.
type FileStore interface {
	// Reads
	Open(name string) (io.ReadCloser, error)
	Stat(name string) (fs.FileInfo, error)
	ReadFile(name string) ([]byte, error)
	ReadDir(name string) ([]fs.DirEntry, error)
	ReadLink(name string) (string, error)
	Walk(root string, fn filepath.WalkFunc) error

	// Writes
	Create(name string) (io.WriteCloser, error)
	OpenFile(name string, flag int, perm fs.FileMode) (io.WriteCloser, error)
	WriteFile(name string, data []byte, perm fs.FileMode) error
	Mkdir(name string, perm fs.FileMode) error

	// Mutations
	Rename(oldpath string, newpath string) error
	Remove(name string) error
	RemoveAll(path string) error
	Symlink(oldname, newname string) error
}

// A forkRewriter is a store that cannot add to a resource fork it holds, only write it anew. A
// client that resumes an upload to one is told to send the fork from its start.
type forkRewriter interface {
	rewritesForks()
}
