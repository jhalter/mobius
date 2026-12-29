package mobius

import (
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// ErrOutsideFileRoot reports a path that is in none of the folders that an OSFileStore serves,
// nor in one that an alias in them has led to.
var ErrOutsideFileRoot = errors.New("path is outside the file root")

// OSFileStore is a FileStore backed by the local filesystem. It serves only the folders that
// AllowRoot has named, the file roots, and whatever the aliases in them lead to.
//
// Every operation runs inside a folder through an os.Root, which the operating system holds it
// to: no path that the store is given can make it read or change anything outside the served
// folders. This does not depend on the names that requests carry having been checked. A store
// that has been told of no folder serves nothing.
//
// An alias (symbolic link) on disk is followed wherever it leads, out of the served folders too:
// what the operator links into the library is part of it. The store follows an alias that leaves
// a folder itself, then acts through the os.Root of the folder that the alias leads into.
type OSFileStore struct {
	libraryChanges
	mu    sync.RWMutex
	roots []*servedRoot

	// linked holds the folders outside the served ones that aliases have led to, as
	// *servedRoot by real path. A path is looked up here only if it is in no served folder: it
	// is one that the store resolved from an alias and was then handed back.
	linked sync.Map
}

var _ FileStore = (*OSFileStore)(nil)

// NewOSFileStore returns a store that serves the given folders.
func NewOSFileStore(roots ...string) *OSFileStore {
	s := &OSFileStore{}
	for _, root := range roots {
		s.AllowRoot(root)
	}
	return s
}

// A rootedStore serves only the folders it is told of, and what aliases in them lead to.
type rootedStore interface {
	AllowRoot(dir string)
}

// servedRoot is a folder that the store serves.
type servedRoot struct {
	given string // absolute path as configured

	mu      sync.Mutex
	real    string // given with every alias in it followed, once the folder exists
	root    *os.Root
	checked time.Time
}

// rootCheckInterval is how often a served folder is checked to still be the one at its path, so
// that a folder which the operator replaced is noticed.
var rootCheckInterval = time.Second

// AllowRoot makes the store serve dir, which need not exist yet. Only paths that the operator
// chose belong here.
func (s *OSFileStore) AllowRoot(dir string) {
	abs, err := filepath.Abs(dir)
	if err != nil || dir == "" {
		return
	}
	s.mu.RLock()
	known := slices.ContainsFunc(s.roots, func(r *servedRoot) bool { return r.given == abs })
	s.mu.RUnlock()
	if known {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.ContainsFunc(s.roots, func(r *servedRoot) bool { return r.given == abs }) {
		// A new slice, so that readers of the old one need no lock.
		s.roots = append(slices.Clone(s.roots), &servedRoot{given: abs})
	}
}

// open returns the os.Root of the folder and the folder's path with aliases followed.
func (r *servedRoot) open() (*os.Root, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.root != nil && time.Since(r.checked) < rootCheckInterval {
		return r.root, r.real, nil
	}
	if r.root != nil {
		now, err := os.Stat(r.given)
		if held, heldErr := r.root.Stat("."); err == nil && heldErr == nil && os.SameFile(now, held) {
			r.checked = time.Now()
			return r.root, r.real, nil
		}
		// The handle is not closed: requests that are using it finish, and it closes when they
		// are done with it.
		r.root = nil
	}
	root, err := os.OpenRoot(r.given)
	if err != nil {
		return nil, "", err
	}
	real, err := filepath.EvalSymlinks(r.given)
	if err != nil {
		_ = root.Close()
		return nil, "", err
	}
	r.root, r.real, r.checked = root, real, time.Now()
	return r.root, r.real, nil
}

// foldsCase is whether paths that differ only in case usually name the same file here.
var foldsCase = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

// relIn returns the path of name inside the folder dir, if name is dir or below it. Both are
// absolute and clean.
func relIn(dir, name string) (string, bool) {
	if dir == "" || len(name) < len(dir) {
		return "", false
	}
	head, rest := name[:len(dir)], name[len(dir):]
	if head != dir && (!foldsCase || !strings.EqualFold(head, dir)) {
		return "", false
	}
	sep := string(filepath.Separator)
	switch {
	case rest == "":
		return ".", true
	case strings.HasSuffix(dir, sep):
		return rest, true
	case strings.HasPrefix(rest, sep):
		return rest[1:], true
	}
	return "", false
}

// find returns the served folder that the absolute path name is in, by the folder's path as
// configured or with aliases followed, and the path of name inside that folder. Of nested folders
// it returns the outermost: an account's root inside the library is part of the library, and an
// item moved or deleted across the edge between them is moved or deleted within one folder.
//
// Choosing a folder here grants nothing by itself: what is then read or changed is whatever the
// os.Root of that folder finds at the path.
func (s *OSFileStore) find(name string) (*servedRoot, string, bool) {
	if r, rel, ok := s.findKnown(name); ok {
		return r, rel, true
	}
	// The real paths of folders that were never opened are not known yet.
	s.mu.RLock()
	roots := s.roots
	s.mu.RUnlock()
	for _, r := range roots {
		_, _, _ = r.open()
	}
	return s.findKnown(name)
}

func (s *OSFileStore) findKnown(name string) (*servedRoot, string, bool) {
	s.mu.RLock()
	roots := s.roots
	s.mu.RUnlock()
	var (
		found    *servedRoot
		foundRel string
		length   = math.MaxInt
	)
	for _, r := range roots {
		r.mu.Lock()
		real := r.real
		r.mu.Unlock()
		for _, dir := range []string{r.given, real} {
			if rel, ok := relIn(dir, name); ok && len(dir) < length {
				found, foundRel, length = r, rel, len(dir)
			}
		}
	}
	return found, foundRel, found != nil
}

// locate returns the served folder for a path given to the store, and the path inside it.
func (s *OSFileStore) locate(op, name string) (*servedRoot, string, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return nil, "", err
	}
	if r, rel, ok := s.find(abs); ok {
		return r, rel, nil
	}
	if r, rel, ok := s.findLinked(abs); ok {
		return r, rel, nil
	}
	return nil, "", &fs.PathError{Op: op, Path: name, Err: ErrOutsideFileRoot}
}

// findLinked returns the outermost folder that an alias has led to which the absolute path name
// is in, and the path of name inside it.
func (s *OSFileStore) findLinked(name string) (found *servedRoot, foundRel string, ok bool) {
	length := math.MaxInt
	s.linked.Range(func(dir, r any) bool {
		if rel, in := relIn(dir.(string), name); in && len(dir.(string)) < length {
			found, foundRel, length = r.(*servedRoot), rel, len(dir.(string))
		}
		return true
	})
	return found, foundRel, found != nil
}

// maxAliasHops is how many aliases one path may lead through.
const maxAliasHops = 40

// follow returns where the path rel inside r leads once the aliases in it are followed, as a
// served folder and a path inside it. The last item of the path is followed only if last is set.
//
// os.Root follows the aliases that stay inside its folder and refuses the others, absolute ones
// among them. This follows every alias in the path, so that one may lead into another served
// folder or out of them all.
func (s *OSFileStore) follow(op, name string, r *servedRoot, rel string, last bool) (*servedRoot, string, error) {
	sep := string(filepath.Separator)
	parts := strings.Split(rel, sep)
	done := "."
	hops := 0
	for i := 0; i < len(parts); i++ {
		next := filepath.Join(done, parts[i])
		if i == len(parts)-1 && !last {
			done = next
			break
		}
		root, real, err := r.open()
		if err != nil {
			return nil, "", err
		}
		info, err := root.Lstat(next)
		if err != nil {
			// What is not there is no alias, and nor is anything below it. The request finds
			// out for itself what is wrong.
			done = filepath.Join(append([]string{done}, parts[i:]...)...)
			break
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			done = next
			continue
		}
		if hops++; hops > maxAliasHops {
			return nil, "", &fs.PathError{Op: op, Path: name, Err: errAliasLoop}
		}
		target, err := root.Readlink(next)
		if err != nil {
			return nil, "", err
		}
		if !filepath.IsAbs(target) {
			// The items before the alias are no aliases, so the path so far is the real one.
			target = filepath.Join(real, done, target)
		}
		target = filepath.Clean(target)
		to, toRel, ok := s.find(target)
		if !ok {
			resolved, err := filepath.EvalSymlinks(target)
			if errors.Is(err, fs.ErrNotExist) {
				return nil, "", &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
			} else if err != nil {
				return nil, "", namedBy(err, name)
			}
			// The alias may reach a served folder by a path that is not the folder's own.
			if to, toRel, ok = s.find(resolved); !ok {
				if to, toRel, err = s.linkedFolder(resolved); err != nil {
					return nil, "", namedBy(err, name)
				}
			}
		}
		r, done = to, "."
		parts = append(strings.Split(toRel, sep), parts[i+1:]...)
		i = -1
	}
	return r, done, nil
}

// linkedFolder returns the folder to reach target through, and the path of target inside it.
// target is where an alias leads, outside every served folder, with no alias left in its path. A
// folder is reached through itself, and a file through the folder that holds it.
func (s *OSFileStore) linkedFolder(target string) (*servedRoot, string, error) {
	info, err := os.Stat(target)
	if err != nil {
		return nil, "", err
	}
	dir, rel := target, "."
	if !info.IsDir() {
		dir, rel = filepath.Dir(target), filepath.Base(target)
	}
	// One servedRoot for each folder, so that a move within it is seen as one.
	r, _ := s.linked.LoadOrStore(dir, &servedRoot{given: dir})
	return r.(*servedRoot), rel, nil
}

// settled reports whether an error from an os.Root says what a request needs to know, so that
// the aliases in its path need no following: a path that leads out of the folder never fails as
// missing or as present.
func settled(err error) bool {
	return err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrExist)
}

// at runs fn on the path of name inside the served folder that holds it. If the path leads through
// an alias that the os.Root does not follow, it runs fn again where that alias leads.
func (s *OSFileStore) at(op, name string, last bool, fn func(root *os.Root, rel string) error) error {
	r, rel, err := s.locate(op, name)
	if err != nil {
		return err
	}
	root, _, err := r.open()
	if err != nil {
		return err
	}
	err = fn(root, rel)
	if settled(err) {
		return namedBy(err, name)
	}
	to, toRel, followErr := s.follow(op, name, r, rel, last)
	if followErr != nil {
		return followErr
	}
	if to == r && toRel == rel {
		return namedBy(err, name)
	}
	if root, _, err = to.open(); err != nil {
		return err
	}
	return namedBy(fn(root, toRel), name)
}

// namedBy gives an error from an os.Root, which names a path inside its folder, the path that the
// store was asked for.
func namedBy(err error, name string) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return &fs.PathError{Op: pathErr.Op, Path: name, Err: pathErr.Err}
	}
	return err
}

func (s *OSFileStore) Mkdir(name string, perm fs.FileMode) error {
	err := s.at("mkdir", name, false, func(root *os.Root, rel string) error { return root.Mkdir(rel, perm) })
	if err == nil {
		s.changed(name, indexMkdir)
	}
	return err
}

func (s *OSFileStore) Stat(name string) (info fs.FileInfo, err error) {
	err = s.at("stat", name, true, func(root *os.Root, rel string) (err error) {
		info, err = root.Stat(rel)
		return err
	})
	return info, err
}

// lstat describes the item at name, which it does not follow if it is an alias.
func (s *OSFileStore) lstat(name string) (info fs.FileInfo, err error) {
	err = s.at("lstat", name, false, func(root *os.Root, rel string) (err error) {
		info, err = root.Lstat(rel)
		return err
	})
	return info, err
}

func (s *OSFileStore) Open(name string) (io.ReadCloser, error) {
	var file *os.File
	err := s.at("open", name, true, func(root *os.Root, rel string) (err error) {
		file, err = root.Open(rel)
		return err
	})
	if err != nil {
		return nil, err
	}
	return file, nil
}

// ReadDir lists the folder at name, sorted by name.
func (s *OSFileStore) ReadDir(name string) (entries []fs.DirEntry, err error) {
	err = s.at("open", name, true, func(root *os.Root, rel string) error {
		dir, err := root.Open(rel)
		if err != nil {
			return err
		}
		defer func() { _ = dir.Close() }()
		entries, err = dir.ReadDir(-1)
		slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		return err
	})
	return entries, err
}

// readNames returns the names of the items in the folder at name, in no order. Unlike ReadDir it
// does not look at the items themselves, which a count of them has no use for.
func (s *OSFileStore) readNames(name string) (names []string, err error) {
	err = s.at("open", name, true, func(root *os.Root, rel string) error {
		dir, err := root.Open(rel)
		if err != nil {
			return err
		}
		defer func() { _ = dir.Close() }()
		names, err = dir.Readdirnames(-1)
		return err
	})
	return names, err
}

// resolvePath only tells where a path leads. Nothing is read from the path it returns except
// through the store, which holds it to the served folders like any other.
func (s *OSFileStore) resolvePath(name string) (string, error) {
	// Compare relative library roots and absolute alias targets in the same namespace.
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	// A path that an alias leads out of the served folders can be read through the store only
	// once the store has followed that alias itself. It does so here, in case this is the first
	// that anything asks of the path.
	if _, _, ok := s.find(resolved); !ok {
		if _, _, ok := s.findLinked(resolved); !ok {
			if r, rel, ok := s.find(abs); ok {
				_, _, _ = s.follow("stat", name, r, rel, true)
			}
		}
	}
	return resolved, nil
}

func (s *OSFileStore) ReadLink(name string) (target string, err error) {
	err = s.at("readlink", name, false, func(root *os.Root, rel string) (err error) {
		target, err = root.Readlink(rel)
		return err
	})
	return target, err
}

// Walk visits the item at root and everything below it, in the order of filepath.Walk and, like
// it, without following aliases.
func (s *OSFileStore) Walk(root string, fn filepath.WalkFunc) error {
	info, err := s.lstat(root)
	if err != nil {
		err = fn(root, nil, err)
	} else {
		err = s.walk(root, info, fn)
	}
	if errors.Is(err, filepath.SkipDir) || errors.Is(err, filepath.SkipAll) {
		return nil
	}
	return err
}

func (s *OSFileStore) walk(name string, info fs.FileInfo, fn filepath.WalkFunc) error {
	if !info.IsDir() {
		return fn(name, info, nil)
	}
	entries, err := s.ReadDir(name)
	if fnErr := fn(name, info, err); err != nil || fnErr != nil {
		return fnErr
	}
	for _, entry := range entries {
		child := filepath.Join(name, entry.Name())
		childInfo, err := s.lstat(child)
		if err != nil {
			if err := fn(child, childInfo, err); err != nil && !errors.Is(err, filepath.SkipDir) {
				return err
			}
			continue
		}
		if err := s.walk(child, childInfo, fn); err != nil && (!childInfo.IsDir() || !errors.Is(err, filepath.SkipDir)) {
			return err
		}
	}
	return nil
}

// Symlink makes newname an alias of oldname. The alias holds the absolute path of oldname: the
// system reads a relative one from the folder that the alias is in, where it would lead somewhere
// other than to oldname. Where the alias leads is decided when it is followed, not here.
func (s *OSFileStore) Symlink(oldname, newname string) error {
	target, err := filepath.Abs(oldname)
	if err != nil {
		return err
	}
	return s.at("symlink", newname, false, func(root *os.Root, rel string) error { return root.Symlink(target, rel) })
}

func (s *OSFileStore) RemoveAll(name string) error {
	err := s.at("removeall", name, false, func(root *os.Root, rel string) error { return root.RemoveAll(rel) })
	if err == nil {
		s.changed(name, indexRemove)
	}
	return err
}

func (s *OSFileStore) Remove(name string) error {
	err := s.at("remove", name, false, func(root *os.Root, rel string) error { return root.Remove(rel) })
	if err == nil {
		s.changed(name, indexRemove)
	}
	return err
}

func (s *OSFileStore) Create(name string) (io.WriteCloser, error) {
	return s.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0666)
}

func (s *OSFileStore) WriteFile(name string, data []byte, perm fs.FileMode) error {
	err := s.at("open", name, true, func(root *os.Root, rel string) error { return root.WriteFile(rel, data, perm) })
	if err == nil {
		s.changed(name, indexWrite)
	}
	return err
}

// Rename moves an item within one folder. A move from one served folder into another, or between
// the two sides of an alias that leaves its folder, fails as a move between two disks does.
func (s *OSFileStore) Rename(oldpath string, newpath string) (result error) {
	defer func() {
		if result == nil {
			s.moved(oldpath, newpath)
		}
	}()
	from, fromRel, err := s.locate("rename", oldpath)
	if err != nil {
		return err
	}
	to, toRel, err := s.locate("rename", newpath)
	if err != nil {
		return err
	}
	rename := func() error {
		if from != to {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: errCrossDevice}
		}
		root, _, err := from.open()
		if err != nil {
			return err
		}
		err = root.Rename(fromRel, toRel)
		var linkErr *os.LinkError
		if errors.As(err, &linkErr) {
			return &os.LinkError{Op: linkErr.Op, Old: oldpath, New: newpath, Err: linkErr.Err}
		}
		return err
	}
	if from == to {
		if err = rename(); settled(err) {
			return err
		}
	}
	firstErr := err
	wasFrom, wasFromRel, wasTo, wasToRel := from, fromRel, to, toRel
	if from, fromRel, err = s.follow("rename", oldpath, from, fromRel, false); err != nil {
		return err
	}
	if to, toRel, err = s.follow("rename", newpath, to, toRel, false); err != nil {
		return err
	}
	if firstErr != nil && from == wasFrom && fromRel == wasFromRel && to == wasTo && toRel == wasToRel {
		return firstErr
	}
	return rename()
}

func (s *OSFileStore) ReadFile(name string) (data []byte, err error) {
	err = s.at("open", name, true, func(root *os.Root, rel string) (err error) {
		data, err = root.ReadFile(rel)
		return err
	})
	return data, err
}

func (s *OSFileStore) OpenFile(name string, flag int, perm fs.FileMode) (io.WriteCloser, error) {
	var file *os.File
	err := s.at("open", name, true, func(root *os.Root, rel string) (err error) {
		file, err = root.OpenFile(rel, flag, perm)
		return err
	})
	if err != nil {
		return nil, err
	}
	if s.index.Load() == nil || isIncomplete(name) {
		return file, nil
	}
	return &libraryWriter{File: file, changes: &s.libraryChanges, path: name}, nil
}
