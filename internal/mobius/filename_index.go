package mobius

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jhalter/hotline"
)

const (
	indexBuildTimeout = 2 * time.Minute
	indexMaxRoots     = 8
	indexMaxDepth     = 256
)

// A store reports committed paths to its server. No storage I/O runs under
// the index mutex, and disabled search needs no change tracking.
type libraryChanges struct {
	index atomic.Pointer[filenameIndex]
}

func (c *libraryChanges) enableIndex(idx *filenameIndex) { c.index.Store(idx) }

type libraryWriter struct {
	*os.File
	changes *libraryChanges
	path    string
}

func (w *libraryWriter) Close() error {
	err := w.File.Close()
	w.changes.changed(w.path, indexWrite)
	return err
}

type indexStore interface {
	enableIndex(*filenameIndex)
	indexFiles(context.Context, string, *indexBuilder) error
}

type filenameIndex struct {
	server *Server
	store  indexStore
	mu     sync.Mutex
	ctx    context.Context
	roots  map[string]*indexBuild
}

type indexBuild struct {
	// The mutex protects the previous snapshot, pending writes, rebuild
	// flag and access time. Closing ready publishes the remaining fields.
	previous   *indexBuild
	pending    map[string]indexChange
	rebuild    bool
	lastUsed   time.Time
	started    time.Time
	ready      chan struct{}
	tree       *indexFolder
	incomplete bool
	err        error
}

var errIndexBusy = errors.New("filename index not ready")

func (idx *filenameIndex) start(ctx context.Context) {
	idx.mu.Lock()
	idx.ctx = ctx
	idx.mu.Unlock()
	idx.server.connWG.Go(func() {
		root := idx.server.Config.FileRoot
		_, _ = idx.load(ctx, root, false)
		interval := time.Duration(idx.server.Config.FileSearchIndexRefreshInterval)
		if interval <= 0 {
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = idx.load(ctx, root, true)
			}
		}
	})
}

// Only operator-configured roots are cache keys. Concurrent callers wait for
// the same build. A slow listing can finish after a client's deadline.
func (idx *filenameIndex) load(ctx context.Context, root string, refresh bool) (*indexBuild, error) {
	root = filepath.Clean(root)
	interval := time.Duration(idx.server.Config.FileSearchIndexRefreshInterval)
	for {
		if ctx.Err() != nil {
			return nil, errIndexBusy
		}
		idx.mu.Lock()
		b := idx.roots[root]
		var previous, base *indexBuild
		if b != nil {
			select {
			case <-b.ready:
				expired := interval > 0 && time.Since(b.started) >= interval
				switch {
				case b.tree == nil || b.rebuild:
					b = nil
				case refresh || expired:
					if len(b.pending) == 0 && refresh {
						previous = b
					}
					b = nil
				case len(b.pending) > 0:
					base, b = b, nil
				}
			default:
			}
		}
		if b == nil {
			if idx.roots[root] == nil && len(idx.roots) >= indexMaxRoots && !idx.evict() {
				idx.mu.Unlock()
				return nil, errIndexBusy
			}
			b = &indexBuild{previous: previous, started: time.Now(), ready: make(chan struct{})}
			idx.roots[root] = b
			parent := idx.ctx
			idx.server.connWG.Go(func() { idx.build(parent, root, b, base) })
		}
		b.lastUsed = time.Now()
		if !refresh && b.previous != nil && !b.rebuild && len(b.pending) == 0 {
			old := b.previous
			idx.mu.Unlock()
			return old, nil
		}
		idx.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, errIndexBusy
		case <-b.ready:
		}
		if b.err != nil {
			return nil, b.err
		}
		if !idx.current(root, b) {
			// Apply writes that arrived during the scan to its result.
			refresh = false
			continue
		}
		return b, nil
	}
}

func (idx *filenameIndex) current(root string, b *indexBuild) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	active := idx.roots[filepath.Clean(root)]
	return active != nil && (active == b || active.previous == b) && !active.rebuild && len(active.pending) == 0
}

// Caller holds mu. In-flight builds must keep their slot.
func (idx *filenameIndex) evict() bool {
	var oldest string
	for root, b := range idx.roots {
		select {
		case <-b.ready:
			if oldest == "" || b.lastUsed.Before(idx.roots[oldest].lastUsed) {
				oldest = root
			}
		default:
		}
	}
	if oldest == "" {
		return false
	}
	delete(idx.roots, oldest)
	return true
}

func (idx *filenameIndex) build(parent context.Context, root string, b, base *indexBuild) {
	defer func() {
		idx.mu.Lock()
		b.previous = nil
		if b.err != nil && base != nil && !b.rebuild {
			// A failed metadata lookup must not lose the batch or force a
			// full scan. Replay it on the next search, with newer writes winning.
			b.tree, b.incomplete = base.tree, base.incomplete
			maps.Copy(base.pending, b.pending)
			b.pending = base.pending
			if len(b.pending) > searchMaxEntries {
				b.pending = nil
				b.rebuild = true
			}
		}
		close(b.ready)
		idx.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(parent, indexBuildTimeout)
	defer cancel()
	builder := indexBuilder{server: idx.server, remaining: searchMaxEntries, nodes: searchMaxEntries}
	if base != nil {
		b.started = base.started
		b.incomplete = base.incomplete
		b.tree, b.err = builder.update(ctx, root, base.tree, base.pending, &b.incomplete)
		return
	}
	err := idx.store.indexFiles(ctx, root, &builder)
	if errors.Is(err, errSearchLimit) {
		b.incomplete = true
	} else if err != nil {
		b.err = err
		if idx.server.Logger != nil && parent.Err() == nil {
			idx.server.Logger.Warn("Cannot build filename index", "root", root, "err", err)
		}
		return
	}
	builder.tree.finish(b.incomplete)
	b.tree = &builder.tree
}

// byName is discarded after assembly. Readers share sorted slices and
// precomputed listing spellings. Only R2 needs to retain sidecar sizes.
type indexFolder struct {
	byName map[string]*indexEntry
	items  []*indexEntry
	nodes  int
	// R2 sidecars are independent objects and can precede their data file.
	forks  map[string]uint64
	marker bool
}

type indexEntry struct {
	name, wire, folded string
	folder             *indexFolder
	dropBox            bool
	ignore             atomic.Pointer[bool]
	size               uint64
	info               *atomic.Pointer[hotline.FileType]
	checkedSize        *atomic.Pointer[uint64]
}

func (f *indexFolder) finish(incomplete bool) {
	f.nodes = len(f.forks)
	for name, e := range f.byName {
		if e.wire == "" {
			continue
		}
		if e.folder != nil {
			e.folder.finish(incomplete)
			f.nodes += e.folder.nodes
		} else {
			if fork := f.byName[rsrcForkNamePrefix+name]; fork != nil && fork.folder == nil {
				e.size += fork.size
			} else if incomplete {
				e.checkedSize = new(atomic.Pointer[uint64])
			}
			if info := f.byName[infoForkNamePrefix+name]; info != nil && info.folder == nil && info.size > 0 {
				e.info = new(atomic.Pointer[hotline.FileType])
			}
		}
		f.nodes++
		f.items = append(f.items, e)
	}
	f.byName = nil
	slices.SortFunc(f.items, func(a, b *indexEntry) int { return strings.Compare(a.name, b.name) })
}

type indexBuilder struct {
	server           *Server
	tree             indexFolder
	remaining, nodes int // bound both raw entries and implicit R2 directories
}

func (b *indexBuilder) add(f *indexFolder, name string, dir bool, size int64, disk *os.Root) (*indexFolder, error) {
	if e := f.byName[name]; e != nil {
		// R2 can hold both a file and a prefix with the same name.
		// ReadDir rejects that prefix, so never descend through it.
		if !dir {
			e.folder = nil
			e.size = uint64(size)
		}
		return e.folder, nil
	}
	if b.nodes <= 0 {
		return nil, errSearchLimit
	}
	if endsAsPartial(name) || !utf8.ValidString(name) {
		return nil, nil
	}
	e := &indexEntry{name: name, size: uint64(size)}
	if isCompanion(name) {
		if dir {
			return nil, nil
		}
		if disk == nil {
			if f.forks == nil {
				f.forks = make(map[string]uint64)
			}
			f.forks[name] = e.size
		}
	} else {
		wire, err := encodeName(b.server.TextEncoder, name)
		if err != nil || len(wire) == 0 || len(wire) > 255 {
			return nil, nil
		}
		local, err := decodeName(b.server.TextDecoder, []byte(wire))
		if err != nil {
			return nil, nil
		}
		if local != name {
			// A composing Mac Roman client may still address the same file
			// on a decomposing disk. Object keys require an exact round trip.
			if disk == nil {
				return nil, nil
			}
			a, err := disk.Lstat(name)
			if err != nil {
				return nil, nil
			}
			c, err := disk.Lstat(local)
			if err != nil || !os.SameFile(a, c) {
				return nil, nil
			}
		}
		visible, err := b.server.TextDecoder.String(wire)
		if err != nil {
			return nil, nil
		}
		e.wire, e.folded = wire, searchText(visible)
		b.server.liveConfig().searchFilter.ignored(e)
		if dir {
			e.folder = &indexFolder{}
			e.dropBox = isDropBox(name)
		}
	}
	if f.byName == nil {
		f.byName = make(map[string]*indexEntry)
	}
	b.nodes--
	f.byName[name] = e
	return e.folder, nil
}

func (s *OSFileStore) indexRoot(root string) (*os.Root, error) {
	served, rel, err := s.locate("open", root)
	if err != nil {
		return nil, err
	}
	base, _, err := served.open()
	if err != nil {
		return nil, err
	}
	return base.OpenRoot(rel)
}

func (s *OSFileStore) indexFiles(ctx context.Context, root string, b *indexBuilder) error {
	dir, err := s.indexRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return b.readDirectory(ctx, dir, &b.tree, 0)
}

func (b *indexBuilder) readDirectory(ctx context.Context, dir *os.Root, f *indexFolder, depth int) error {
	if depth >= indexMaxDepth {
		return errSearchLimit
	}
	handle, err := dir.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = handle.Close() }()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch, err := handle.ReadDir(min(256, b.remaining+1))
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, d := range batch {
			if b.remaining <= 0 {
				return errSearchLimit
			}
			b.remaining--
			if d.Type()&fs.ModeSymlink != 0 {
				continue
			}
			info, err := dir.Lstat(d.Name())
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				continue
			}
			child, err := b.add(f, d.Name(), info.IsDir(), info.Size(), dir)
			if err != nil {
				return err
			}
			if child == nil {
				continue
			}
			sub, err := dir.OpenRoot(d.Name())
			if err == nil {
				err = b.readDirectory(ctx, sub, child, depth+1)
				_ = sub.Close()
			}
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
				delete(f.byName, d.Name())
				continue
			}
			if err != nil {
				return err
			}
		}
	}
}

func (s *R2FileStore) indexFiles(ctx context.Context, root string, b *indexBuilder) error {
	prefix := dirPrefix(s.key(root))
	return s.visitObjects(ctx, prefix, func(o r2Object) error {
		if b.remaining <= 0 {
			return errSearchLimit
		}
		b.remaining--
		if o.key == prefix {
			b.tree.marker = true
			return nil
		}
		path, ok := strings.CutPrefix(o.key, prefix)
		dir := strings.HasSuffix(path, "/")
		path = strings.TrimSuffix(path, "/")
		if !ok || path == "." || !fs.ValidPath(path) || o.size < 0 {
			return nil
		}
		if strings.Count(path, "/") >= indexMaxDepth {
			return errSearchLimit
		}
		f := &b.tree
		for {
			name, rest, more := strings.Cut(path, "/")
			child, err := b.add(f, name, more || dir, o.size, nil)
			if !more && dir && child != nil {
				child.marker = true
			}
			if err != nil || child == nil || !more {
				return err
			}
			f, path = child, rest
		}
	})
}
