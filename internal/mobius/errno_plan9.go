package mobius

import "errors"

// Plan 9 describes errors with strings, and its syscall package has no ENOSPC, ELOOP or EXDEV:
// the store's own errors stand in for them, and a full disk is told like any other failure.
var (
	errNoSpace     = errors.New("no space left on device")
	errAliasLoop   = errors.New("too many levels of symbolic links")
	errCrossDevice = errors.New("cross-device link")
)
