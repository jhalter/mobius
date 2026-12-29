//go:build !windows

package mobius

import "path/filepath"

// storedPath returns name as it is: only Windows gives an item a second name.
func (s *OSFileStore) storedPath(name string) (string, error) {
	return filepath.Abs(name)
}
