package mobius

import (
	"bytes"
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

// The lengths in bytes that the original servers cut text to, and the longest message board
// post they accept.
const (
	maxChatSubjectLen    = 255
	maxFileCommentLen    = 200
	maxPrivateMessageLen = 4096
	maxBoardPostLen      = 8192
)

// nickname returns name as other users are shown it. As on the original servers, each control
// character becomes a "*": a carriage return in a name would start a line of its own in other
// users' chat windows.
func nickname(name []byte) []byte {
	if len(name) == 0 {
		return []byte(blankNickname)
	}
	name = cutText(name, maxNicknameLen)
	for i, c := range name {
		if c < 0x20 || c == 0x7f {
			name = bytes.Clone(name)
			for j := i; j < len(name); j++ {
				if name[j] < 0x20 || name[j] == 0x7f {
					name[j] = '*'
				}
			}
			break
		}
	}
	return name
}

// cutText returns no more than the first limit bytes of text, without splitting a character
// where the text is UTF-8.
func cutText(text []byte, limit int) []byte {
	if len(text) <= limit {
		return text
	}
	if utf8.Valid(text) {
		return []byte(truncateUTF8(string(text), limit))
	}
	return text[:limit:limit]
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
