package mobius

import (
	"unicode/utf8"

	"github.com/jhalter/hotline"
)

const (
	// maxNicknameLen is the length in bytes the original servers cut names to. The original
	// clients keep no more of a name than this, so a longer one looks to them like a change of
	// name each time they are sent it.
	maxNicknameLen = 31

	// blankNickname stands in for an empty name, as on the original servers.
	blankNickname = "***"
)

// nickname returns name as other users are shown it.
func nickname(name []byte) []byte {
	if len(name) == 0 {
		return []byte(blankNickname)
	}
	if len(name) <= maxNicknameLen {
		return name
	}
	if utf8.Valid(name) {
		return []byte(truncateUTF8(string(name), maxNicknameLen))
	}
	return name[:maxNicknameLen:maxNicknameLen]
}

// nicknameBanned reports whether the client's name is banned, either as it is shown or as the
// client sent it: a ban may have been made for a name that is now cut short.
func (cc *ClientConn) nicknameBanned(sent []byte) bool {
	if cc.Server.BanList == nil {
		return false
	}
	shown := string(cc.GetUserName())
	if cc.Server.BanList.IsNicknameBanned(shown) {
		return true
	}
	return sent != nil && string(sent) != shown && cc.Authorize(hotline.AccessAnyName) &&
		cc.Server.BanList.IsNicknameBanned(string(sent))
}
