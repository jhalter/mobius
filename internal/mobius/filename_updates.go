package mobius

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/jhalter/hotline"
)

type indexChange struct {
	kind changeKind
	size int64 // exact object length for indexObject, including zero
}

type changeKind uint8

const (
	indexWrite changeKind = iota + 1
	indexMkdir
	indexRemove
	indexMove
	indexObject
	indexFork
)

// Keep both sides of a move in the same batch, including moves that cross an
// account root. A promotion from staging affects only the finished name.
func (c *libraryChanges) moved(from, to string) {
	kind := indexMove
	if isIncomplete(from) {
		kind = indexWrite
	}
	c.recordChange(from, to, indexChange{kind: kind})
}

func (c *libraryChanges) changed(name string, kind changeKind) {
	c.recordChange("", name, indexChange{kind: kind})
}

func (c *libraryChanges) stored(from, name string, size int64) {
	c.recordChange(from, name, indexChange{kind: indexObject, size: size})
}

func (c *libraryChanges) recordChange(from, name string, change indexChange) {
	if idx := c.index.Load(); idx != nil {
		idx.mu.Lock()
		defer idx.mu.Unlock()
		if from != "" {
			idx.record(from, indexChange{kind: indexRemove})
		}
		idx.record(name, change)
	}
}

// record runs under mu. Only the current build receives writes. Once a
// replacement starts, the old build and its batch are immutable.
func (idx *filenameIndex) record(name string, change indexChange) {
	if isIncomplete(name) {
		return
	}
	for root, b := range idx.roots {
		if b.rebuild {
			continue
		}
		var rel string
		var inside, ancestor bool
		if r2, ok := idx.store.(*R2FileStore); ok {
			key, prefix := r2.key(name), r2.key(root)
			rel, inside = strings.CutPrefix(key, dirPrefix(prefix))
			rel = filepath.FromSlash(rel)
			ancestor = key == prefix || strings.HasPrefix(prefix, dirPrefix(key))
		} else {
			path, err := filepath.Abs(name)
			if err != nil {
				continue
			}
			base, err := filepath.Abs(root)
			if err != nil {
				continue
			}
			rel, inside = relIn(base, path)
			_, ancestor = relIn(path, base)
		}
		if ancestor {
			b.rebuild = true
			continue
		}
		if !inside || rel == "." {
			continue
		}
		// Keep distinct fork events until the batch is applied. A rename
		// or retry may include data and both sidecars for the same name.
		if b.pending == nil {
			b.pending = make(map[string]indexChange)
		}
		if len(b.pending) >= searchMaxEntries {
			b.rebuild = true
			b.pending = nil
			continue
		}
		b.pending[rel] = change
	}
}

func (b *indexBuilder) update(ctx context.Context, root string, old *indexFolder, changes map[string]indexChange, incomplete *bool) (*indexFolder, error) {
	var disk *os.Root
	if s, ok := b.server.FS.(*OSFileStore); ok {
		var err error
		disk, err = s.indexRoot(root)
		if err != nil {
			return nil, err
		}
		defer func() { _ = disk.Close() }()
	}
	return b.patchFolder(ctx, root, disk, old, changes, 0, incomplete)
}

// Copy only folders on changed paths. Readers using the old snapshot can
// finish without locks. Untouched entries and entire subtrees are shared.
func (b *indexBuilder) patchFolder(ctx context.Context, dir string, disk *os.Root, old *indexFolder, changes map[string]indexChange, depth int, incomplete *bool) (*indexFolder, error) {
	if depth >= indexMaxDepth {
		*incomplete = true
		return &indexFolder{}, nil
	}
	next := &indexFolder{nodes: old.nodes, marker: old.marker, forks: old.forks}
	copiedForks := false
	groups := make(map[string]map[string]indexChange)
	for path, change := range changes {
		name, rest, _ := strings.Cut(path, string(filepath.Separator))
		if rest == "" && isCompanion(name) {
			raw, ok := forkOwner(name)
			if !ok {
				continue
			}
			if disk == nil {
				if !copiedForks {
					next.forks = maps.Clone(old.forks)
					if next.forks == nil {
						next.forks = make(map[string]uint64)
					}
					copiedForks = true
				}
				_, exists := next.forks[name]
				switch {
				case change.kind == indexRemove && exists:
					delete(next.forks, name)
					next.nodes--
				case change.kind == indexObject && !exists && next.nodes >= searchMaxEntries:
					*incomplete = true
				case change.kind == indexObject:
					if !exists {
						next.nodes++
					}
					next.forks[name] = uint64(change.size)
				}
			}
			name = raw
			change = indexChange{kind: indexFork}
		}
		if groups[name] == nil {
			groups[name] = make(map[string]indexChange)
		}
		if change.kind != indexFork || groups[name][rest].kind == 0 {
			groups[name][rest] = change
		}
	}
	// The old entries are already sorted. Binary search for each change
	// and copy the spans between them without inspecting their contents.
	next.items = make([]*indexEntry, 0, len(old.items)+len(groups))
	rest := old.items
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		group := groups[name]
		i, found := slices.BinarySearchFunc(rest, name, func(e *indexEntry, name string) int { return strings.Compare(e.name, name) })
		next.items = append(next.items, rest[:i]...)
		rest = rest[i:]
		var prior *indexEntry
		if found {
			prior, rest = rest[0], rest[1:]
			next.nodes -= prior.count()
		}
		change := group[""]
		if disk == nil && change.kind == indexFork && !*incomplete {
			// A sidecar can arrive before its data file or outlive it.
			// It must not create a visible file by itself.
			if prior == nil || prior.folder != nil {
				if prior == nil && len(group) == 1 {
					continue
				}
				change = indexChange{}
			} else {
				change = indexChange{kind: indexObject, size: int64(prior.size - old.forks[rsrcForkNamePrefix+name])}
			}
		}
		delete(group, "")
		e, err := b.patchEntry(ctx, dir, disk, name, prior, change, group, next.forks, depth, incomplete)
		if errors.Is(err, errSearchLimit) {
			*incomplete = true
			continue
		}
		if err != nil {
			return nil, err
		}
		if e == nil {
			continue
		}
		if disk == nil && prior != nil && e.info != nil && prior.info != nil {
			if _, replaced := changes[infoForkNamePrefix+name]; !replaced {
				e.info = prior.info
			}
		}
		if next.nodes+e.count() > searchMaxEntries {
			*incomplete = true
			continue
		}
		next.nodes += e.count()
		next.items = append(next.items, e)
	}
	next.items = append(next.items, rest...)
	return next, nil
}

func forkOwner(name string) (string, bool) {
	for _, prefix := range []string{infoForkNamePrefix, rsrcForkNamePrefix} {
		if raw, ok := strings.CutPrefix(name, prefix); ok {
			return raw, raw != "." && filepath.IsLocal(raw) && filepath.Base(raw) == raw && !isCompanion(raw)
		}
	}
	return "", false
}

func (e *indexEntry) count() int {
	if e.folder == nil {
		return 1
	}
	return 1 + e.folder.nodes
}

func (b *indexBuilder) patchEntry(ctx context.Context, dir string, disk *os.Root, name string, prior *indexEntry, change indexChange, children map[string]indexChange, forks map[string]uint64, depth int, incomplete *bool) (*indexEntry, error) {
	kind := change.kind
	if kind == indexRemove && len(children) == 0 {
		return nil, nil
	}
	path := filepath.Join(dir, name)
	r2, _ := b.server.FS.(*R2FileStore)
	stat := func(leaf string) (fs.FileInfo, error) {
		if disk != nil {
			return disk.Lstat(leaf)
		}
		info, err := r2.headInfoContext(ctx, r2.key(filepath.Join(dir, leaf)))
		if isNotFound(err) {
			return nil, fs.ErrNotExist
		}
		return info, err
	}
	size := change.size
	folder := kind == indexMkdir || kind == 0 || kind == indexRemove || kind == indexMove
	if disk != nil || (!folder && kind != indexObject) {
		fi, err := stat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, nil
		case err != nil:
			return nil, err
		case !fi.IsDir() && !fi.Mode().IsRegular():
			return nil, nil
		default:
			folder, size = fi.IsDir(), fi.Size()
		}
	}
	var f indexFolder
	if _, err := b.add(&f, name, folder, size, disk); err != nil {
		return nil, err
	}
	e := f.byName[name]
	if e == nil || e.wire == "" {
		return nil, nil
	}
	if !folder {
		if disk == nil && !*incomplete && kind == indexObject {
			e.size += forks[rsrcForkNamePrefix+name]
			if forks[infoForkNamePrefix+name] > 0 {
				e.info = new(atomic.Pointer[hotline.FileType])
			}
			return e, nil
		}
		for _, prefix := range []string{rsrcForkNamePrefix, infoForkNamePrefix} {
			fi, err := stat(prefix + name)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if !fi.Mode().IsRegular() {
				continue
			}
			if prefix == rsrcForkNamePrefix {
				e.size += uint64(fi.Size())
			} else if fi.Size() > 0 {
				e.info = new(atomic.Pointer[hotline.FileType])
			}
		}
		return e, nil
	}
	if kind == indexMove {
		// Only a moved directory may bring a previously unindexed subtree.
		sub := indexBuilder{server: b.server, remaining: b.remaining, nodes: b.nodes}
		err := b.server.filenames.store.indexFiles(ctx, path, &sub)
		b.remaining, b.nodes = sub.remaining, sub.nodes
		if err != nil && !errors.Is(err, errSearchLimit) {
			return nil, err
		}
		if err != nil {
			*incomplete = true
		}
		sub.tree.finish(err != nil)
		e.folder = &sub.tree
		return e, nil
	}
	if (kind == 0 || (disk == nil && kind == indexMkdir)) && prior != nil && prior.folder != nil {
		e.folder = prior.folder
	}
	if disk == nil && kind == indexMkdir {
		copyFolder := *e.folder
		copyFolder.marker = true
		e.folder = &copyFolder
	}
	if len(children) == 0 {
		return e, nil
	}
	var child *os.Root
	var err error
	if disk != nil {
		child, err = disk.OpenRoot(name)
		if err != nil {
			return nil, err
		}
		defer func() { _ = child.Close() }()
	}
	e.folder, err = b.patchFolder(ctx, path, child, e.folder, children, depth+1, incomplete)
	if err != nil {
		return nil, err
	}
	if r2 != nil && len(e.folder.items) == 0 && len(e.folder.forks) == 0 && !e.folder.marker {
		// Only an explicit marker keeps an empty R2 folder alive.
		return nil, nil
	}
	return e, nil
}
