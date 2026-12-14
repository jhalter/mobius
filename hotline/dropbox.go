package hotline

import (
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
)

// ErrDropBoxAccess indicates an attempt to read a restricted Drop Box.
var ErrDropBoxAccess = errors.New("not allowed to view drop boxes")

func isDropBox(name string) bool {
	return strings.Contains(strings.ToLower(name), "drop box")
}

// ReadFileStore applies the client's Drop Box permission to library reads.
// Uploads deliberately use the original store, since a Drop Box accepts deposits.
func (cc *ClientConn) ReadFileStore() FileStore {
	return cc.storeForReads(cc.Server.FS)
}

func (cc *ClientConn) storeForReads(store FileStore) FileStore {
	if cc != nil && cc.Authorize(AccessViewDropBoxes) {
		return store
	}
	return restrictedStore{store}
}

type restrictedStore struct {
	FileStore
}

// Only directories confer protection. A public file named "Drop Box instructions"
// remains readable. Check both the requested path and the target of any aliases.
func (s restrictedStore) readPath(name string, directory bool) (string, error) {
	protected := func(p string) bool {
		if !directory {
			p = filepath.Dir(p)
		}
		return isDropBox(p)
	}
	if protected(filepath.Clean(name)) {
		return "", ErrDropBoxAccess
	}
	// Only the OS backend supports aliases. Use the checked target for reads.
	if resolver, ok := s.FileStore.(interface{ resolvePath(string) (string, error) }); ok {
		target, err := resolver.resolvePath(name)
		if err != nil {
			return "", err
		}
		if protected(target) {
			return "", ErrDropBoxAccess
		}
		return target, nil
	}
	return name, nil
}

func (s restrictedStore) Stat(name string) (fs.FileInfo, error) {
	if isDropBox(filepath.Dir(name)) {
		return nil, ErrDropBoxAccess
	}
	info, err := s.FileStore.Stat(name)
	if err != nil {
		return nil, err
	}
	if _, err := s.readPath(name, info.IsDir()); err != nil {
		return nil, err
	}
	return info, nil
}

func (s restrictedStore) Open(name string) (io.ReadCloser, error) {
	target, err := s.readPath(name, false)
	if err != nil {
		return nil, err
	}
	return s.FileStore.Open(target)
}

func (s restrictedStore) ReadFile(name string) ([]byte, error) {
	target, err := s.readPath(name, false)
	if err != nil {
		return nil, err
	}
	return s.FileStore.ReadFile(target)
}

func (s restrictedStore) ReadDir(name string) ([]fs.DirEntry, error) {
	target, err := s.readPath(name, true)
	if err != nil {
		return nil, err
	}
	return s.FileStore.ReadDir(target)
}

// Filter the same tree for transfer size, item count and the actual stream.
func (s restrictedStore) Walk(root string, fn filepath.WalkFunc) error {
	if _, err := s.readPath(root, true); err != nil {
		return err
	}
	return s.FileStore.Walk(root, func(name string, info fs.FileInfo, err error) error {
		if info != nil && info.IsDir() && isDropBox(info.Name()) {
			return filepath.SkipDir
		}
		if info != nil && info.Mode()&fs.ModeSymlink != 0 {
			if _, err := s.Stat(name); errors.Is(err, ErrDropBoxAccess) {
				return nil
			}
		}
		return fn(name, info, err)
	})
}
