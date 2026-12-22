package mobius

// isConnReset always reports false because Plan 9 describes network errors with
// strings, and its syscall package has no ECONNRESET or EPIPE.
func isConnReset(error) bool { return false }
