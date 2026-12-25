package mobius

import (
	"path/filepath"
	"strings"
	"sync"
)

// activeUploads records where uploads are being saved while their transfers run. Its zero value is
// ready to use.
type activeUploads struct {
	mu    sync.Mutex
	paths map[string]int // by the full path of the file or folder being uploaded
}

// begin records an upload to path, until the function that it returns is called.
func (u *activeUploads) begin(path string) (end func()) {
	path = filepath.Clean(path)
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.paths == nil {
		u.paths = make(map[string]int)
	}
	u.paths[path]++

	return func() {
		u.mu.Lock()
		defer u.mu.Unlock()

		if u.paths[path]--; u.paths[path] == 0 {
			delete(u.paths, path)
		}
	}
}

// active reports whether the file at path is being uploaded, alone or in a folder.
func (u *activeUploads) active(path string) bool {
	path = filepath.Clean(path)
	u.mu.Lock()
	defer u.mu.Unlock()

	for p := range u.paths {
		if path == p || strings.HasPrefix(path, p+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
