//go:build !plan9

package mobius

import "syscall"

// The system's errors for a full disk, for aliases that lead in a circle, and for a move from
// one disk to another.
var (
	errNoSpace     error = syscall.ENOSPC
	errAliasLoop   error = syscall.ELOOP
	errCrossDevice error = syscall.EXDEV
)
