package mobius

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"math"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jhalter/hotline"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	searchMaxHits    = 200
	searchMaxBody    = 60 << 10
	searchMaxEntries = 100000
	searchTimeout    = 5 * time.Second
	searchBusy       = "Server is busy. Please try again."
	searchFailed     = "Unable to complete search."
	searchBadQuery   = "Invalid search request."
	searchNotFound   = "Folder not found."
)

func (s *Server) negotiatedCapabilities(login *Transaction) hotline.Capabilities {
	supported := hotline.LargeFiles
	if s.filenames != nil {
		supported |= hotline.CapabilityFileSearch
	}
	return hotline.ParseCapabilities(login.Field(hotline.FieldCapabilities).Data) & supported
}

func (cc *ClientConn) searchError(t *Transaction, reason uint16) []Transaction {
	message := searchFailed
	switch reason {
	case hotline.SearchInvalidRequest:
		message = searchBadQuery
	case hotline.SearchFolderUnavailable:
		message = searchNotFound
	case hotline.SearchBusy:
		message = searchBusy
	case hotline.SearchDeclined:
		message = "Search declined."
	}
	reply := cc.NewErrReply(t, message)
	reply[0].Fields = append(reply[0].Fields, hotline.SearchErrorField(reason))
	return reply
}

// decodeRequest receives a complete frame from the request assembler. For a
// negotiated search only, treat a broken field list as a missing query. This
// preserves the ID and runs the usual flood, agreement and dispatch checks.
// Framing errors still end the session in the assembler.
func (cc *ClientConn) decodeRequest(t *Transaction, frame []byte) error {
	err := t.UnmarshalBinary(frame)
	if !cc.fileSearch || len(frame) < 20 || frame[1] != 0 ||
		hotline.TranType(binary.BigEndian.Uint16(frame[2:4])) != hotline.TranSearchFiles {
		return err
	}
	if err != nil {
		*t = Transaction{Type: hotline.TranSearchFiles, ID: binary.BigEndian.Uint32(frame[4:8])}
		return nil
	}
	// The classic decoder permits trailing bytes after the declared fields.
	size := 20 + 2
	for _, field := range t.Fields {
		size += 4 + len(field.Data)
	}
	if size != len(frame) {
		t.Fields = nil
	}
	return nil
}

// HandleSearchFiles returns immediate refusals through ordinary dispatch. A
// successful submission answers directly on the originating session, so an ID
// reused after disconnect can never receive an earlier user's results.
func HandleSearchFiles(cc *ClientConn, t *Transaction) []Transaction {
	if !cc.fileSearch {
		return cc.NewErrReply(t, ErrMsgUnknownTransaction)
	}
	if t.ID == 0 || t.ErrorCode != 0 {
		return cc.searchError(t, hotline.SearchInvalidRequest)
	}
	wire := t.wire()
	req, err := hotline.ParseFileSearch(&wire)
	if err != nil {
		return cc.searchError(t, hotline.SearchInvalidRequest)
	}
	query, err := cc.TextDecoder().String(string(req.Query))
	if err != nil || !utf8.ValidString(query) || strings.TrimSpace(query) == "" {
		return cc.searchError(t, hotline.SearchInvalidRequest)
	}
	// Validate the session encoding without rewriting the path. The index
	// compares the original components with the exact bytes in a listing.
	for _, component := range req.Path {
		decoded, err := cc.TextDecoder().String(component)
		if err != nil || !utf8.ValidString(decoded) {
			return cc.searchError(t, hotline.SearchInvalidRequest)
		}
	}
	job := &searchRequest{t: t, scope: req.Path, query: query}
	cc.searchMu.Lock()
	defer cc.searchMu.Unlock()
	if cc.disconnected.Load() {
		return nil
	}
	if cc.searchCancel != nil {
		// Keep one worker and only the newest refinement, even if a filesystem
		// call cannot be interrupted. A displaced waiting search has no hits.
		cc.searchCancel()
		waiting := cc.nextSearch
		cc.nextSearch = job
		if waiting != nil {
			return []Transaction{cc.NewReply(waiting.t, hotline.SearchStatus(true))}
		}
		return nil
	}
	select {
	case cc.Server.searchSlots <- struct{}{}:
		cc.startSearch(job)
		return nil
	default:
		return cc.searchError(t, hotline.SearchBusy)
	}
}

type searchRequest struct {
	t     *Transaction
	scope hotline.FilePath
	query string
}

// Caller holds searchMu and a server slot. A replacement inherits the slot
// after the previous search has stopped using the index.
func (cc *ClientConn) startSearch(job *searchRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), searchTimeout)
	cc.searchCancel = cancel
	cc.Server.connWG.Go(func() {
		var reply Transaction
		defer func() {
			cancel()
			if r := recover(); r != nil {
				cc.Logger.Error("Search failed", "err", r)
				reply = cc.searchError(job.t, hotline.SearchFailed)[0]
			}
			cc.searchMu.Lock()
			if next := cc.nextSearch; next != nil && !cc.disconnected.Load() {
				cc.nextSearch = nil
				cc.startSearch(next)
			} else {
				cc.searchCancel = nil
				<-cc.Server.searchSlots
			}
			cc.searchMu.Unlock()
			if !cc.disconnected.Load() {
				cc.Send(reply)
			}
		}()
		reply = cc.runFileSearch(ctx, job.t, job.scope, job.query)
	})
}

type fileSearch struct {
	cc            *ClientConn
	config        *Config
	query         string
	ctx           context.Context
	viewDropBoxes bool
	incomplete    bool
	probes        int
	fields        []hotline.Field
	size          int
}

func searchText(s string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFC.String(s)))
}

var errSearchLimit = errors.New("search limit reached")
var errSearchScope = errors.New("search scope unavailable")

func (cc *ClientConn) runFileSearch(ctx context.Context, t *Transaction, scope hotline.FilePath, query string) Transaction {
	account := cc.GetAccount()
	root := cc.FileRoot()
	q := fileSearch{
		cc: cc, config: cc.Server.liveConfig(), query: searchText(query),
		ctx: ctx, viewDropBoxes: cc.Authorize(hotline.AccessViewDropBoxes),
		fields: []hotline.Field{hotline.SearchStatus(false)}, size: 8,
	}
	idx := cc.Server.filenames
	build, err := idx.load(ctx, root, false)
	if err == nil {
		q.incomplete = build.incomplete
		err = q.walk(build.tree, root, nil, scope)
		if !idx.current(root, build) {
			err = errIndexBusy // Discard matches from an outdated snapshot.
		}
	}
	if account == nil || cc.GetAccount() != account || cc.Server.liveConfig() != q.config {
		return cc.searchError(t, hotline.SearchFailed)[0]
	}
	switch {
	case errors.Is(err, errIndexBusy) && errors.Is(ctx.Err(), context.Canceled):
		// Superseded without a usable snapshot.
		return cc.NewReply(t, hotline.SearchStatus(true))
	case errors.Is(err, errIndexBusy):
		return cc.searchError(t, hotline.SearchBusy)[0]
	case errors.Is(err, errSearchScope), errors.Is(err, fs.ErrPermission), errors.Is(err, fs.ErrNotExist):
		return cc.searchError(t, hotline.SearchFolderUnavailable)[0]
	case err != nil && !errors.Is(err, errSearchLimit):
		return cc.searchError(t, hotline.SearchFailed)[0]
	case err != nil || build.incomplete || ctx.Err() != nil:
		q.fields[0] = hotline.SearchStatus(true)
	}
	return cc.NewReply(t, q.fields...)
}

func (q *fileSearch) stopped() bool {
	return q.cc.disconnected.Load() || q.ctx.Err() != nil
}

func (q *fileSearch) visible(e *indexEntry) bool {
	if e.folder == nil && !q.cc.largeFiles && e.size > math.MaxUint32 {
		return false
	}
	return !q.config.searchFilter.ignored(e)
}

// The two decision addresses identify both the rules and the result. A new
// set of rules invalidates cached decisions without walking the library.
// A reader of an older configuration can only cache its own rules' token.
type searchFilter struct {
	patterns   []*regexp.Regexp
	show, hide *bool
}

func newSearchFilter(patterns []string) *searchFilter {
	if len(patterns) == 0 {
		return nil
	}
	f := &searchFilter{show: new(false), hide: new(true)}
	for _, pattern := range patterns {
		if re, err := regexp.Compile(pattern); err == nil {
			f.patterns = append(f.patterns, re)
		}
	}
	return f
}

func (f *searchFilter) ignored(e *indexEntry) bool {
	if f == nil {
		return false
	}
	if decision := e.ignore.Load(); decision == f.show || decision == f.hide {
		return *decision
	}
	result := f.show
	for _, pattern := range f.patterns {
		if pattern.MatchString(e.name) {
			result = f.hide
			break
		}
	}
	e.ignore.Store(result)
	return *result
}

// Resolve the scope using only exact listing bytes. The index contains the
// stored names, so the Drop Box test also covers Windows long names.
func (q *fileSearch) walk(folder *indexFolder, dir string, parent, scope hotline.FilePath) error {
	for _, e := range folder.items {
		if q.stopped() {
			return errSearchLimit
		}
		if len(scope) > 0 && e.wire != scope[0] || !q.visible(e) {
			continue
		}
		descend := e.folder != nil && (!e.dropBox || q.viewDropBoxes)
		if len(scope) > 0 {
			if !descend {
				return errSearchScope
			}
			return q.walk(e.folder, filepath.Join(dir, e.name), append(parent, e.wire), scope[1:])
		}
		// A truncated tree cannot supply reliable folder counts. Still
		// search the indexed files beneath those folders.
		if (!q.incomplete || e.folder == nil) && strings.Contains(e.folded, q.query) {
			// A late resource-fork lookup can still exclude a classic client's match.
			// Check eligibility before the limit, and fetch other metadata only for returned hits.
			var size uint64
			if e.folder == nil {
				var ok bool
				size, ok = q.fileSize(dir, e)
				if !ok {
					return errSearchLimit
				}
				if !q.cc.largeFiles && size > math.MaxUint32 {
					continue
				}
			}
			if len(q.fields)-1 >= searchMaxHits {
				return errSearchLimit
			}
			result := hotline.FileSearchHit{Parent: parent, Item: hotline.FileNameWithInfo{Name: []byte(e.wire)}}
			if e.folder != nil {
				result.Item.Type = fileTypeFLDR
				if descend {
					for _, child := range e.folder.items {
						if q.stopped() {
							return errSearchLimit
						}
						if q.visible(child) {
							result.Item.Size++
						}
					}
				}
			} else {
				ft := e.fileType(q.ctx, q.cc.Server.FS, dir)
				if q.stopped() {
					return errSearchLimit
				}
				result.Item.Type, result.Item.Creator = ft.TypeCode, ft.CreatorCode
				result.Item.Size = uint32(min(size, math.MaxUint32))
				if q.cc.largeFiles {
					result.Size64 = &size
				}
			}
			hit, err := result.Field()
			if err != nil || q.size+4+len(hit.Data) > searchMaxBody {
				return errSearchLimit
			}
			q.fields = append(q.fields, hit)
			q.size += 4 + len(hit.Data)
		}
		if descend {
			if err := q.walk(e.folder, filepath.Join(dir, e.name), append(parent, e.wire), nil); err != nil {
				return err
			}
		}
	}
	if len(scope) > 0 {
		return errSearchScope
	}
	return nil
}

// A truncated listing can stop between a file and its resource fork.
// Check only matching, unpaired files and remember the answer. Bound these
// probes even if every file turns out to exceed a classic client's limit.
func (q *fileSearch) fileSize(dir string, e *indexEntry) (uint64, bool) {
	if e.checkedSize == nil {
		return e.size, true
	}
	if size := e.checkedSize.Load(); size != nil {
		return *size, true
	}
	if q.probes >= searchMaxHits {
		return 0, false
	}
	q.probes++
	path := filepath.Join(dir, rsrcForkNamePrefix+e.name)
	var info fs.FileInfo
	var err error
	switch s := q.cc.Server.FS.(type) {
	case *OSFileStore:
		info, err = s.lstat(path)
	case *R2FileStore:
		info, err = s.headInfoContext(q.ctx, s.key(path))
		if isNotFound(err) {
			err = fs.ErrNotExist
		}
	default:
		return 0, false
	}
	size := e.size
	if err == nil && info.Mode().IsRegular() {
		size += uint64(info.Size())
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, false
	}
	e.checkedSize.Store(&size)
	return size, true
}

// Only matching files with a known information fork need an additional read.
// Cache the codes, never the payload. As in file lists, a damaged fork falls
// back to the filename's type.
func (e *indexEntry) fileType(ctx context.Context, store FileStore, dir string) hotline.FileType {
	if e.info == nil {
		return hotline.FileTypeFromFilename(e.name)
	}
	if ft := e.info.Load(); ft != nil {
		return *ft
	}
	path := filepath.Join(dir, infoForkNamePrefix+e.name)
	var r io.ReadCloser
	var err error
	if r2, ok := store.(*R2FileStore); ok {
		r, err = r2.open(ctx, path)
	} else {
		r, err = store.Open(path)
	}
	if err != nil {
		return hotline.FileTypeFromFilename(e.name)
	}
	defer func() { _ = r.Close() }()
	// The filename and comment each have a 16-bit length.
	data, err := io.ReadAll(io.LimitReader(r, 74+2*math.MaxUint16))
	if err != nil {
		return hotline.FileTypeFromFilename(e.name)
	}
	var info hotline.InfoFork
	ft := hotline.FileTypeFromFilename(e.name)
	if info.UnmarshalBinary(data) == nil {
		ft.TypeCode, ft.CreatorCode = info.TypeSignature, info.CreatorSignature
	}
	e.info.Store(&ft)
	return ft
}
