package mobius

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/jhalter/hotline"
)

// ErrDropBoxAccess indicates an attempt to read a restricted Drop Box.
var ErrDropBoxAccess = errors.New("not allowed to view drop boxes")

// errDropBoxDirectory is the error for a Drop Box itself, which the listing of its parent shows.
var errDropBoxDirectory = fmt.Errorf("restricted directory: %w", ErrDropBoxAccess)

func isDropBox(name string) bool {
	return strings.Contains(foldName(name), "drop box")
}

// listsDropBox reports whether the item at name is a Drop Box that the client sees in a file
// list without being let into it: a folder with a Drop Box's name, in a folder the client may
// read.
func (cc *ClientConn) listsDropBox(name string) bool {
	name = filepath.Clean(name)
	if !isDropBox(filepath.Base(name)) {
		return false
	}
	if _, err := cc.ReadFileStore().Stat(filepath.Dir(name)); err != nil {
		return false
	}
	info, err := cc.Server.FS.Stat(name)
	return err == nil && info.IsDir()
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
	return dropBoxRules(store, root)
}

// dropBoxRules returns the Drop Box rules for the library of store under root.
func dropBoxRules(store FileStore, root string) restrictedStore {
	s := restrictedStore{FileStore: store, root: root}
	s.names, _ = store.(storedNamer)
	return s
}

// wholeStore returns store without the Drop Box rules that it may apply.
func wholeStore(store FileStore) FileStore {
	if s, ok := store.(restrictedStore); ok {
		return s.FileStore
	}
	return store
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
	return dropBoxRules(cc.Server.FS, cc.FileRoot()).checkChange(filepath.Clean(name))
}

// checkChange applies the Drop Box rule to the item at name. A directory is protected by its
// own name as well as its parents', a file only by its parents', so a public file named
// "Drop Box instructions" can still be managed.
func (s restrictedStore) checkChange(name string) error {
	// The directory rule matches every path the file rule does, so a path it clears needs no
	// Stat. When the type cannot be determined, the stricter directory rule applies.
	if !s.protected(name, true) {
		return nil
	}
	directory := true
	if info, err := s.FileStore.Stat(name); err == nil {
		directory = info.IsDir()
	}
	if s.protected(name, directory) {
		return ErrDropBoxAccess
	}
	return nil
}

// A storedNamer is a store whose filesystem may know an item by a name that its folder does not
// list it under, such as the short name "DROPBO~1" that Windows gives a folder called
// "Drop Box". storedPath returns name with each item in it called what its folder lists it as.
// It follows no alias, and leaves the part of name that does not exist as it is.
type storedNamer interface {
	storedPath(name string) (string, error)
}

// A pathResolver is a store with aliases. resolvePath returns the path that name leads to once
// every alias in it is followed.
type pathResolver interface {
	resolvePath(string) (string, error)
}

// restrictedStore is a file store as a client without View Drop Boxes may read it.
//
// A Drop Box is a folder of the library with "drop box" in its name, or an alias with such a name
// that leads to a folder. What is protected is decided from the names in the path that a client
// asks for, and from nothing else: where an alias in that path leads does not matter. An alias
// with another name that leads into a Drop Box is therefore as readable as a folder there with
// that name would be. Clients without View Drop Boxes cannot make one, since they can alias
// nothing in a Drop Box, and for an operator who places one it is a way to publish an item.
//
// foldName folds together every spelling that a filesystem takes for the same name.
type restrictedStore struct {
	FileStore
	root  string
	names storedNamer // nil for a store whose items have one name each
}

// protected reports whether the item at name is a Drop Box or inside one. Only directories
// confer protection: a public file named "Drop Box instructions" remains readable.
func (s restrictedStore) protected(name string, directory bool) bool {
	if protectedUnder(s.root, name, directory) {
		return true
	}
	// A second name that a filesystem gives an item has a tilde in it. No such name is given to
	// an item whose own name would do, and one with "drop box" in it has a space, which a second
	// name cannot have.
	if s.names == nil || !strings.Contains(name, "~") {
		return false
	}
	stored, err := s.names.storedPath(name)
	if err != nil {
		return true // what cannot be told apart from a Drop Box is taken for one
	}
	root := s.root
	if root != "" {
		if root, err = s.names.storedPath(root); err != nil {
			return true
		}
	}
	return protectedUnder(root, stored, directory)
}

// protectedUnder reports whether name is the path of a Drop Box or of an item in one. Only the
// library hierarchy defines Drop Boxes: the names of the folders that lead to root do not
// count. The full path is checked if it is not under root.
func protectedUnder(root, name string, directory bool) bool {
	if !isDropBox(name) {
		return false
	}
	if root != "" {
		if rel, err := filepath.Rel(root, name); err == nil && filepath.IsLocal(rel) {
			name = rel
		}
	}
	if !directory {
		name = filepath.Dir(name)
	}
	return isDropBox(name)
}

// readPath returns ErrDropBoxAccess if the client may not read the item at name, and otherwise
// the path to read it from.
func (s restrictedStore) readPath(name string, directory bool) (string, error) {
	name = filepath.Clean(name)
	if s.protected(name, directory) {
		return "", ErrDropBoxAccess
	}
	return name, nil
}

// Stat describes a file or folder outside any Drop Box. For a Drop Box itself the error is
// errDropBoxDirectory.
func (s restrictedStore) Stat(name string) (fs.FileInfo, error) {
	name, err := s.readPath(name, false)
	if err != nil {
		return nil, err
	}
	info, err := s.FileStore.Stat(name)
	if err != nil {
		return nil, err
	}
	if info.IsDir() && s.protected(name, true) {
		return nil, errDropBoxDirectory
	}
	return info, nil
}

func (s restrictedStore) Open(name string) (io.ReadCloser, error) {
	name, err := s.readPath(name, false)
	if err != nil {
		return nil, err
	}
	return s.FileStore.Open(name)
}

func (s restrictedStore) ReadFile(name string) ([]byte, error) {
	name, err := s.readPath(name, false)
	if err != nil {
		return nil, err
	}
	return s.FileStore.ReadFile(name)
}

func (s restrictedStore) ReadDir(name string) ([]fs.DirEntry, error) {
	name, err := s.readPath(name, true)
	if err != nil {
		return nil, err
	}
	return s.FileStore.ReadDir(name)
}

func (s restrictedStore) readNames(name string) ([]string, error) {
	name, err := s.readPath(name, true)
	if err != nil {
		return nil, err
	}
	return itemNames(s.FileStore, name)
}

// Walk visits what the client may read under root, in the order of filepath.Walk and without
// following aliases below root. Root itself may be an alias to a folder. The same tree gives a
// folder download its size, its item count and its stream.
func (s restrictedStore) Walk(root string, fn filepath.WalkFunc) error {
	info, err := s.Stat(root)
	if errors.Is(err, ErrDropBoxAccess) {
		return err
	}
	if err != nil {
		return fn(root, nil, err)
	}
	if err := s.walk(root, info, fn); !errors.Is(err, filepath.SkipDir) && !errors.Is(err, filepath.SkipAll) {
		return err
	}
	return nil
}

// walk visits the item at name and, if it is a folder, what is in it. Like filepath.Walk, it
// returns filepath.SkipDir to skip what is left of the folder that the item is in.
func (s restrictedStore) walk(name string, info fs.FileInfo, fn filepath.WalkFunc) error {
	if !info.IsDir() {
		return fn(name, info, nil)
	}
	err := fn(name, info, nil)
	var entries []fs.DirEntry
	if err == nil {
		if entries, err = s.ReadDir(name); err != nil {
			err = fn(name, info, err)
		}
	}
	for _, entry := range entries {
		child := filepath.Join(name, entry.Name())
		childInfo, infoErr := entry.Info()
		switch {
		case infoErr != nil:
			err = fn(child, nil, infoErr)
		case childInfo.IsDir() && isDropBox(entry.Name()):
			continue
		case childInfo.Mode()&fs.ModeSymlink != 0:
			if _, statErr := s.Stat(child); errors.Is(statErr, ErrDropBoxAccess) {
				continue
			}
			err = fn(child, childInfo, nil) // an alias is listed, not followed
		default:
			err = s.walk(child, childInfo, fn)
		}
		if err != nil {
			break
		}
	}
	if errors.Is(err, filepath.SkipDir) {
		return nil // skips this folder, or what is left of it
	}
	return err
}

// IsDropBoxPath reports whether the last item of fp names a Drop Box folder.
func IsDropBoxPath(fp hotline.FilePath) bool {
	if len(fp) == 0 {
		return false
	}

	return isDropBox(fp[len(fp)-1])
}
