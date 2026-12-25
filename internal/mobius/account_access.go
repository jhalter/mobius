package mobius

import (
	"bytes"
	"errors"
	"strings"

	"github.com/jhalter/hotline"
)

// holdsAll reports whether the client holds every permission set in access. Account
// maintenance must never let a client act beyond its own permissions: it may not grant an
// access bit it lacks, nor change or delete an account that has one.
func holdsAll(cc *ClientConn, access hotline.AccessBitmap) bool {
	var own hotline.AccessBitmap
	copy(own[:], cc.AccessBytes())

	for i := range own {
		if access[i]&^own[i] != 0 {
			return false
		}
	}
	return true
}

// User flags that Hotline 1.9.1 sends besides those in the hotline package. The 1.9 client shows
// them in the status column of its user list.
const (
	userFlagAllAccess hotline.UserFlags = 1 << 4 // The account has every permission.
	userFlagNoAccess  hotline.UserFlags = 1 << 5 // The account has no permission at all.
)

// allAccess holds the permissions that 1.9.1 asks of an account to call it all-powerful: every
// one that the original clients can grant except "Don't Show Agreement", which is no power.
var allAccess = func() hotline.AccessBitmap {
	var bits hotline.AccessBitmap
	for a := hotline.AccessDeleteFile; a <= hotline.AccessSendPrivMsg; a++ {
		switch a {
		case hotline.AccessCloseChat, hotline.AccessShowInList, hotline.AccessChangeOwnPass, 19, hotline.AccessNoAgreement:
		default:
			bits.Set(a)
		}
	}
	return bits
}()

// hasAllAccess reports whether access holds every permission in allAccess.
func hasAllAccess(access hotline.AccessBitmap) bool {
	for i, want := range allAccess {
		if want&^access[i] != 0 {
			return false
		}
	}
	return true
}

// accountCreateErrMsg maps an error from creating an account to the reply sent to the client. The
// original server says that a login exists when it is empty or has a colon in it, too.
func (cc *ClientConn) accountCreateErrMsg(err error, login string) string {
	switch {
	case errors.Is(err, ErrAccountExists), login == "", strings.Contains(login, ":"):
		return cc.errText(ErrMsgAccountExistsTemplate, login)
	case errors.Is(err, ErrInvalidLogin):
		return ErrMsgInvalidLogin
	default:
		return cc.errText(ErrMsgCreateAccountTemplate, login, failureReason(err))
	}
}

// accountUpdateErrMsg maps an error from changing an account to the reply sent to the client.
func (cc *ClientConn) accountUpdateErrMsg(err error, login string) string {
	if errors.Is(err, ErrAccountNotFound) {
		return cc.errText(ErrMsgAccountNotFoundTemplate, login)
	}
	return cc.errText(ErrMsgModifyAccountTemplate, login, failureReason(err))
}

// passwordPlaceholder is sent by HandleGetUser in place of an account's password. Clients that
// echo it back when saving other changes mean "unchanged", not "set the password to x".
const passwordPlaceholder = "x"

// passwordUnchanged reports whether a password field in an account update means "keep the current
// password": a single zero byte, or the placeholder HandleGetUser sent. Real passwords arrive
// obfuscated (each byte is 255 minus the typed byte), so the placeholder only collides with a
// one-character password of byte 0x87, which is "á" in Mac Roman.
func passwordUnchanged(field []byte) bool {
	return bytes.Equal(field, []byte{0}) || string(field) == passwordPlaceholder
}
