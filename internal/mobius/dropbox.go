package mobius

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"

	"github.com/jhalter/hotline"
)

// ErrDropBoxAccess indicates an attempt to read a restricted Drop Box.
var ErrDropBoxAccess = errors.New("not allowed to view drop boxes")

// Parent listings may show a directory alias, but never a protected file alias.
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

// heldReadFileStore is ReadFileStore for a caller that holds lockMoves or holdMoves already. The
// store it returns does not hold the moves itself: the lock is not one to take twice.
func (cc *ClientConn) heldReadFileStore() FileStore {
	if cc.Authorize(hotline.AccessViewDropBoxes) {
		return cc.Server.FS
	}
	rules := cc.dropBoxRules(cc.Server.FS, cc.FileRoot())
	rules.moves = nil
	return rules
}

func (cc *ClientConn) storeForReads(store FileStore, root string) FileStore {
	if cc != nil && cc.Authorize(hotline.AccessViewDropBoxes) {
		return store
	}
	return cc.dropBoxRules(store, root)
}

// dropBoxRules returns the Drop Box rules for the library of store under root.
func (cc *ClientConn) dropBoxRules(store FileStore, root string) restrictedStore {
	s := restrictedStore{FileStore: store, root: root}
	if aliases, ok := store.(pathResolver); ok {
		s.aliases = aliases
		if root != "" {
			// If the root cannot be resolved, retain full checks on alias targets.
			s.resolvedRoot, _ = aliases.resolvePath(root)
		}
		if cc != nil && cc.Server != nil {
			s.moves = &cc.Server.moves
		}
	}
	return s
}

// lockMoves is for a request that moves, renames or aliases an item. Such a change can make a
// path lead somewhere else: an alias moved to where a folder was makes the folder's path lead
// into the alias's target. A request that checks a path and then uses it must not have one happen
// in between, so the caller holds this from its own Drop Box check until its change is made.
// Only stores with aliases need it. It returns the function that unlocks.
func (s *Server) lockMoves() (unlock func()) {
	if _, ok := s.FS.(pathResolver); !ok {
		return func() {}
	}
	s.moves.Lock()
	return s.moves.Unlock
}

// holdMoves keeps the requests that lockMoves is for from running until the returned function is
// called. It is for a request that checks a path and then uses it without moving anything.
func (s *Server) holdMoves() (release func()) {
	if _, ok := s.FS.(pathResolver); !ok {
		return func() {}
	}
	s.moves.RLock()
	return s.moves.RUnlock
}

// CheckDropBoxChange returns ErrDropBoxAccess when a client without View Drop Boxes asks to
// rename, move, delete, alias or change the info of an item that is a Drop Box or inside one.
// Reads alone are not enough to protect a Drop Box: renaming the folder removes "drop box" from
// its name, and moving a file out puts it in a readable folder. Depositing into a Drop Box stays
// allowed, so only the item being changed is checked, never a destination.
//
// The caller holds lockMoves or holdMoves from this check until it has made the change.
func (cc *ClientConn) CheckDropBoxChange(name string) error {
	if cc.Authorize(hotline.AccessViewDropBoxes) {
		return nil
	}
	return cc.dropBoxRules(cc.Server.FS, cc.FileRoot()).checkChange(filepath.Clean(name))
}

// checkChange applies the Drop Box rule to the item at name. A directory is protected by its
// own name as well as its parents', a file only by its parents', so a public file named
// "Drop Box instructions" can still be managed.
//
// The path is checked as the client gave it, with its parent folders resolved, and in full as
// the filesystem has it:
//   - An alias among the parent folders can place the item inside a Drop Box under a harmless
//     path. If the parents cannot be resolved the item cannot exist there, and the change fails
//     on its own.
//   - The filesystem can know the item by another name than the one it shows, such as the short
//     name "DROPBO~1" that Windows gives a folder called "Drop Box".
//
// An item that is an alias is not resolved itself: changing an alias does not change its target,
// whose reads stay protected.
func (s restrictedStore) checkChange(name string) error {
	paths := []string{name}
	if s.aliases != nil {
		if parent, err := s.aliases.resolvePath(filepath.Dir(name)); err == nil {
			paths = append(paths, filepath.Join(parent, filepath.Base(name)))
		}
		if _, err := s.ReadLink(name); err != nil {
			if stored, err := s.aliases.resolvePath(name); err == nil {
				paths = append(paths, stored)
			}
		}
	}
	for _, path := range paths {
		// The directory rule matches every path the file rule does, so a path it clears needs no
		// Stat. When the type cannot be determined, the stricter directory rule applies.
		if !s.protected(path, true) {
			continue
		}
		directory := true
		if info, err := s.FileStore.Stat(name); err == nil {
			directory = info.IsDir()
		}
		if s.protected(path, directory) {
			return ErrDropBoxAccess
		}
	}
	return nil
}

// A pathResolver is a store with aliases. resolvePath returns the path that name leads to once
// every alias in it is followed, with each name as the filesystem has it where the system can
// tell.
type pathResolver interface {
	resolvePath(string) (string, error)
}

// restrictedStore is a file store as a client without View Drop Boxes may read it.
//
// A Drop Box is a folder of the library with "drop box" in its name. What is protected is decided
// from paths alone, by protected, and a read is safe if these hold:
//   - Every read goes through readPath, which checks the path that the client gave and the path
//     that it leads to once aliases are followed, then reads from the latter.
//   - No path leads somewhere else between that check and the read. The requests that could make
//     it do so are kept out meanwhile: see Server.lockMoves.
//   - foldName folds together every spelling that a filesystem takes for the same name.
type restrictedStore struct {
	FileStore
	root, resolvedRoot string
	aliases            pathResolver  // nil for a store without aliases
	moves              *sync.RWMutex // Server.moves, nil for a store without aliases
}

// hold keeps paths leading where they do until the returned function is called. The methods that
// call it must not call each other while they hold it.
func (s restrictedStore) hold() (release func()) {
	if s.moves == nil {
		return func() {}
	}
	s.moves.RLock()
	return s.moves.RUnlock
}

// protected reports whether the item at name is a Drop Box or inside one. Only directories
// confer protection: a public file named "Drop Box instructions" remains readable.
//
// Only the library hierarchy defines Drop Boxes. A path can be under either the configured root
// or its alias target. Keep checking the full path for targets outside both roots.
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

// readPath returns the path to read the item at name from, or ErrDropBoxAccess if the client
// may not read it. Both the requested path and the target of any aliases are checked.
func (s restrictedStore) readPath(name string, directory bool) (string, error) {
	name = filepath.Clean(name)
	if s.protected(name, directory) {
		return "", ErrDropBoxAccess
	}
	if s.aliases == nil {
		return name, nil
	}
	// Use the checked target for reads.
	target, err := s.aliases.resolvePath(name)
	if err != nil {
		// Whether an item exists in a Drop Box is not for this client to know, also when an
		// alias leads there.
		parent, parentErr := s.aliases.resolvePath(filepath.Dir(name))
		if parentErr == nil && s.protected(filepath.Join(parent, filepath.Base(name)), false) {
			return "", ErrDropBoxAccess
		}
		return "", err
	}
	if s.protected(target, directory) {
		return "", ErrDropBoxAccess
	}
	return target, nil
}

// Stat describes a file or folder outside any Drop Box. For a Drop Box itself, or an alias to a
// folder in one, the error is errDropBoxDirectory.
func (s restrictedStore) Stat(name string) (fs.FileInfo, error) {
	defer s.hold()()
	target, err := s.readPath(name, false)
	if err != nil {
		return nil, err
	}
	// The item is described under the name it was asked for by, which an alias has too.
	info, err := s.FileStore.Stat(name)
	if err != nil {
		return nil, err
	}
	if info.IsDir() && (s.protected(filepath.Clean(name), true) || s.protected(target, true)) {
		return nil, errDropBoxDirectory
	}
	return info, nil
}

func (s restrictedStore) Open(name string) (io.ReadCloser, error) {
	defer s.hold()()
	target, err := s.readPath(name, false)
	if err != nil {
		return nil, err
	}
	return s.FileStore.Open(target)
}

func (s restrictedStore) ReadFile(name string) ([]byte, error) {
	defer s.hold()()
	target, err := s.readPath(name, false)
	if err != nil {
		return nil, err
	}
	return s.FileStore.ReadFile(target)
}

func (s restrictedStore) ReadDir(name string) ([]fs.DirEntry, error) {
	defer s.hold()()
	target, err := s.readPath(name, true)
	if err != nil {
		return nil, err
	}
	return s.FileStore.ReadDir(target)
}

// Walk visits what the client may read under root, in the order of filepath.Walk and without
// following aliases below root. The same tree gives a folder download its size, its item count
// and its stream.
func (s restrictedStore) Walk(root string, fn filepath.WalkFunc) error {
	if s.aliases == nil {
		if _, err := s.readPath(root, true); err != nil {
			return err
		}
		return s.FileStore.Walk(root, func(name string, info fs.FileInfo, err error) error {
			if info != nil && info.IsDir() && isDropBox(info.Name()) && filepath.Clean(name) != filepath.Clean(root) {
				return filepath.SkipDir
			}
			return fn(name, info, err)
		})
	}
	// The store's own walk would list each folder by its path some time after that path was
	// checked. Listing through ReadDir checks every folder as it is read.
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
