package mobius

import "github.com/jhalter/hotline"

const requestHeaderLen = 20

// newRequestAssembler returns what splits one client's stream into requests, putting together
// those that are sent in parts as Hotline Server 1.9.1 does: see hotline.TransactionAssembler.
//
// Unlike that server, which keeps every unfinished request for as long as the connection lasts,
// it holds no more than fit in maxRequestSize, and no more than 16 of them. A client that goes
// beyond is disconnected. A header that announces more than maxRequestSize ends the session
// before its body is read, as on 1.9.1.
func newRequestAssembler() *hotline.TransactionAssembler {
	return &hotline.TransactionAssembler{MaxSize: maxRequestSize - requestHeaderLen}
}
