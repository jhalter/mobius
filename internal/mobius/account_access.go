package mobius

import (
	"errors"
	"fmt"

	"github.com/jhalter/mobius/hotline"
)

// holdsAll reports whether the client holds every permission set in access. Account
// maintenance must never let a client act beyond its own permissions: it may not grant an
// access bit it lacks, nor change or delete an account that has one.
func holdsAll(cc *hotline.ClientConn, access hotline.AccessBitmap) bool {
	var own hotline.AccessBitmap
	copy(own[:], cc.AccessBytes())

	for i := range own {
		if access[i]&^own[i] != 0 {
			return false
		}
	}
	return true
}

// accountUpdateErrMsg maps an account manager error to the reply sent to the client.
func accountUpdateErrMsg(err error, login string) string {
	switch {
	case errors.Is(err, ErrInvalidLogin):
		return ErrMsgInvalidLogin
	case errors.Is(err, ErrAccountExists):
		return fmt.Sprintf(ErrMsgLoginInUseTemplate, login)
	case errors.Is(err, ErrAccountNotFound):
		return ErrMsgAccountNotFound
	default:
		return ErrMsgUpdateAccount
	}
}
