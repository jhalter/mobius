package mobius

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/jhalter/hotline"
)

// ErrDropBoxAccess indicates an attempt to read a restricted Drop Box.
var ErrDropBoxAccess = errors.New("not allowed to view drop boxes")

// Parent listings may show a directory alias, but never a protected file alias.
var errDropBoxDirectory = fmt.Errorf("restricted directory: %w", ErrDropBoxAccess)

func isDropBox(name string) bool {
	// Some filesystems, such as HFS+, ignore invisible characters when they look up a name.
	visible := strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
			return -1
		}
		return r
	}, name)
	return strings.Contains(strings.ToLower(visible), "drop box")
}

// ReadFileStore applies the client's Drop Box permission to library reads.
// Uploads deliberately use the original store, since a Drop Box accepts deposits.
func (cc *ClientConn) ReadFileStore() FileStore {
	return cc.storeForReads(cc.Server.FS, cc.FileRoot())
}

func (cc *ClientConn) storeForReads(store FileStore, root string) FileStore {
	if cc != nil && cc.Authorize(hotline.AccessViewDropBoxes) {
		return store
	}
	s := restrictedStore{FileStore: store, root: root}
	if resolver, ok := store.(pathResolver); ok && root != "" {
		// If the root cannot be resolved, retain full checks on alias targets.
		s.resolvedRoot, _ = resolver.resolvePath(root)
	}
	return s
}

// CheckDropBoxChange returns ErrDropBoxAccess when a client without View Drop Boxes asks to
// rename, move, delete, alias or change the info of an item that is a Drop Box or inside one.
// Reads alone are not enough to protect a Drop Box: renaming the folder removes "drop box" from
// its name, and moving a file out puts it in a readable folder. Depositing into a Drop Box stays
// allowed, so only the item being changed is checked, never a destination.
func (cc *ClientConn) CheckDropBoxChange(name string) error {
	if cc.Authorize(hotline.AccessViewDropBoxes) {
		return nil
	}
	s := restrictedStore{FileStore: cc.Server.FS, root: cc.FileRoot()}
	if resolver, ok := s.FileStore.(pathResolver); ok && s.root != "" {
		s.resolvedRoot, _ = resolver.resolvePath(s.root)
	}
	return s.checkChange(filepath.Clean(name))
}

// checkChange applies the Drop Box rule to the item at name. A directory is protected by its
// own name as well as its parents'; a file only by its parents', so a public file named
// "Drop Box instructions" can still be managed.
//
// An alias among the parent folders can place the item inside a Drop Box under a harmless path,
// so the path with its parents resolved is checked too. The item itself is not resolved: changing
// an alias does not move its target, whose reads stay protected. If the parents cannot be
// resolved the item cannot exist there, and the change fails on its own.
func (s restrictedStore) checkChange(name string) error {
	candidates := []string{name}
	if resolver, ok := s.FileStore.(pathResolver); ok {
		if parent, err := resolver.resolvePath(filepath.Dir(name)); err == nil {
			candidates = append(candidates, filepath.Join(parent, filepath.Base(name)))
		}
	}
	for _, candidate := range candidates {
		// The directory rule matches every path the file rule does, so a path it clears needs no
		// Stat. When the type cannot be determined, the stricter directory rule applies.
		if !s.protected(candidate, true) {
			continue
		}
		directory := true
		if info, err := s.FileStore.Stat(name); err == nil {
			directory = info.IsDir()
		}
		if s.protected(candidate, directory) {
			return ErrDropBoxAccess
		}
	}
	return nil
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

// IsDropBoxPath reports whether the last item of fp names a Drop Box folder.
func IsDropBoxPath(fp hotline.FilePath) bool {
	if len(fp) == 0 {
		return false
	}

	return isDropBox(fp[len(fp)-1])
}
