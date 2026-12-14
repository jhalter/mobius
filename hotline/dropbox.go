package hotline

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
)

// ErrDropBoxAccess indicates an attempt to read a restricted Drop Box.
var ErrDropBoxAccess = errors.New("not allowed to view drop boxes")

// Parent listings may show a directory alias, but never a protected file alias.
var errDropBoxDirectory = fmt.Errorf("restricted directory: %w", ErrDropBoxAccess)

func isDropBox(name string) bool {
	return strings.Contains(strings.ToLower(name), "drop box")
}

// ReadFileStore applies the client's Drop Box permission to library reads.
// Uploads deliberately use the original store, since a Drop Box accepts deposits.
func (cc *ClientConn) ReadFileStore() FileStore {
	return cc.storeForReads(cc.Server.FS, cc.FileRoot())
}

func (cc *ClientConn) storeForReads(store FileStore, root string) FileStore {
	if cc != nil && cc.Authorize(AccessViewDropBoxes) {
		return store
	}
	s := restrictedStore{FileStore: store, root: root}
	if resolver, ok := store.(pathResolver); ok && root != "" {
		// If the root cannot be resolved, retain full checks on alias targets.
		s.resolvedRoot, _ = resolver.resolvePath(root)
	}
	return s
}

type pathResolver interface {
	resolvePath(string) (string, error)
}

type restrictedStore struct {
	FileStore
	root, resolvedRoot string
}

// Only the library hierarchy defines Drop Boxes. A walk can use either the
// configured root or its alias target. Keep checking the full path for targets
// outside both roots.
func (s restrictedStore) protected(name string, directory bool) bool {
	if !isDropBox(name) {
		return false
	}
	for _, root := range []string{s.root, s.resolvedRoot} {
		if root == "" {
			continue
		}
		if rel, err := filepath.Rel(root, name); err == nil && filepath.IsLocal(rel) {
			name = rel
			break
		}
	}
	if !directory {
		name = filepath.Dir(name)
	}
	return isDropBox(name)
}

// Only directories confer protection. A public file named "Drop Box instructions"
// remains readable. Check both the requested path and the target of any aliases.
func (s restrictedStore) readPath(name string, directory bool) (string, error) {
	if s.protected(filepath.Clean(name), directory) {
		return "", ErrDropBoxAccess
	}
	// Only the OS backend supports aliases. Use the checked target for reads.
	if resolver, ok := s.FileStore.(pathResolver); ok {
		target, err := resolver.resolvePath(name)
		if err != nil {
			return "", err
		}
		if s.protected(target, directory) {
			return "", ErrDropBoxAccess
		}
		return target, nil
	}
	return name, nil
}

func (s restrictedStore) Stat(name string) (fs.FileInfo, error) {
	if s.protected(name, false) {
		return nil, ErrDropBoxAccess
	}
	info, err := s.FileStore.Stat(name)
	if err != nil {
		return nil, err
	}
	if _, err := s.readPath(name, info.IsDir()); err != nil {
		if info.IsDir() && errors.Is(err, ErrDropBoxAccess) {
			return nil, errDropBoxDirectory
		}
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

// A symlinked library root may itself point through other aliases. Walk its
// canonical target so the paths match the resolved root used by readPath.
func (s restrictedStore) ReadLink(name string) (string, error) {
	target, err := s.FileStore.ReadLink(name)
	if err == nil && s.resolvedRoot != "" && filepath.Clean(name) == filepath.Clean(s.root) {
		return s.resolvedRoot, nil
	}
	return target, err
}

// Filter the same tree for transfer size, item count and the actual stream.
func (s restrictedStore) Walk(root string, fn filepath.WalkFunc) error {
	if _, err := s.readPath(root, true); err != nil {
		return err
	}
	return s.FileStore.Walk(root, func(name string, info fs.FileInfo, err error) error {
		if info != nil && info.IsDir() && isDropBox(info.Name()) && filepath.Clean(name) != filepath.Clean(root) {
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
