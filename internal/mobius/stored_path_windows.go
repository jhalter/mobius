package mobius

import (
	"path/filepath"
	"syscall"
)

// storedPath returns name with the short names in it, such as "DROPBO~1", replaced by the names
// that their folders list. The system only tells the names of items that exist, so what is left
// of name after the last item that does is returned as it is.
func (s *OSFileStore) storedPath(name string) (string, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	rest := ""
	for existing := abs; ; {
		long, err := longPathName(existing)
		if err == nil {
			return filepath.Join(long, rest), nil
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", err
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
}

func longPathName(name string) (string, error) {
	p, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return "", err
	}
	buf := make([]uint16, 512)
	for {
		n, err := syscall.GetLongPathName(p, &buf[0], uint32(len(buf)))
		if err != nil {
			return "", err
		}
		if n <= uint32(len(buf)) {
			return syscall.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n)
	}
}
