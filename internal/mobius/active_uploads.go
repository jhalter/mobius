package mobius

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
)

// errUploadRunning ends a transfer that would upload what another transfer is uploading.
var errUploadRunning = errors.New("another upload to this path is running")

// activeUploads records where uploads are being saved while their transfers run. Its zero value is
// ready to use.
type activeUploads struct {
	mu    sync.Mutex
	paths map[string]struct{} // by uploadKey of the file or folder being uploaded
}

// uploadKey returns path as uploads are told apart by: where the file system takes names that
// differ only in case for one, so does this.
func uploadKey(path string) string {
	path = filepath.Clean(path)
	if foldsCase {
		path = strings.ToLower(path)
	}
	return path
}

// within reports whether the item at key a is the one at key b or inside it.
func within(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+string(filepath.Separator))
}

// begin records an upload to path, until the function that it returns is called. ok is false, and
// nothing is recorded, if an upload to path is running already, or one to a folder that path is in
// or that is in path: two uploads would write the same files at the same time.
func (u *activeUploads) begin(path string) (end func(), ok bool) {
	key := uploadKey(path)
	u.mu.Lock()
	defer u.mu.Unlock()

	for running := range u.paths {
		if within(key, running) || within(running, key) {
			return func() {}, false
		}
	}
	if u.paths == nil {
		u.paths = make(map[string]struct{})
	}
	u.paths[key] = struct{}{}

	return func() {
		u.mu.Lock()
		defer u.mu.Unlock()

		delete(u.paths, key)
	}, true
}

// active reports whether the file at path is being uploaded, alone or in a folder.
func (u *activeUploads) active(path string) bool {
	key := uploadKey(path)
	u.mu.Lock()
	defer u.mu.Unlock()

	for running := range u.paths {
		if within(key, running) {
			return true
		}
	}
	return false
}

// activeIn reports whether an upload is running to the folder at path, to anything in it, or to a
// folder that it is in: a folder upload saves into the folders below the one it names.
func (u *activeUploads) activeIn(path string) bool {
	key := uploadKey(path)
	u.mu.Lock()
	defer u.mu.Unlock()

	for running := range u.paths {
		if within(running, key) || within(key, running) {
			return true
		}
	}
	return false
}
