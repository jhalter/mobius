//go:build !plan9

package mobius

import (
	"errors"
	"syscall"
)

// isConnReset reports whether err means the peer dropped the connection.
func isConnReset(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}
