package mobius

import (
	"encoding/binary"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

// GetUser sends "x" in place of a password. A client that sends it back while saving other
// changes must not replace the account's password with "x".
func TestE2E_PasswordPlaceholderLeavesPasswordUnchanged(t *testing.T) {
	s := startE2EServer(t)

	var modAccess hotline.AccessBitmap
	for _, bit := range []hotline.Access{hotline.AccessModifyUser, hotline.AccessOpenUser, hotline.AccessNoAgreement} {
		modAccess.Set(bit)
	}
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("mod", "Moderator", string(hotline.Obfuscate([]byte("mod-pw"))), modAccess)))
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("target", "Target", string(hotline.Obfuscate([]byte("secret"))), hotline.AccessBitmap{})))
	mod := connectE2E(t, s.addr, "mod", "mod-pw")

	passwordIs := func(password string) bool {
		hash := s.srv.AccountManager.Get("target").Password
		return bcrypt.CompareHashAndPassword([]byte(hash), hotline.Obfuscate([]byte(password))) == nil
	}

	reply := mod.roundTrip(newReq(hotline.TranGetUser, hotline.NewField(hotline.FieldUserLogin, []byte("target"))))
	require.False(t, isError(reply))
	placeholder := reply.Field(hotline.FieldUserPassword).Data
	require.Equal(t, []byte(passwordPlaceholder), placeholder)

	t.Run("SetUser", func(t *testing.T) {
		reply := mod.roundTrip(newReq(hotline.TranSetUser,
			hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("target"))),
			hotline.NewField(hotline.FieldUserName, []byte("Renamed by SetUser")),
			hotline.NewField(hotline.FieldUserPassword, placeholder),
			hotline.NewField(hotline.FieldUserAccess, make([]byte, 8)),
		))
		require.False(t, isError(reply))
		assert.Equal(t, "Renamed by SetUser", s.srv.AccountManager.Get("target").Name)
		assert.True(t, passwordIs("secret"))
	})

	t.Run("UpdateUser", func(t *testing.T) {
		fields := []hotline.Field{
			hotline.NewField(hotline.FieldData, hotline.Obfuscate([]byte("target"))),
			hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("target"))),
			hotline.NewField(hotline.FieldUserName, []byte("Renamed by UpdateUser")),
			hotline.NewField(hotline.FieldUserPassword, placeholder),
			hotline.NewField(hotline.FieldUserAccess, make([]byte, 8)),
		}
		block := binary.BigEndian.AppendUint16(nil, uint16(len(fields)))
		for _, f := range fields {
			encoded, err := f.MarshalBinary()
			require.NoError(t, err)
			block = append(block, encoded...)
		}
		reply := mod.roundTrip(newReq(hotline.TranUpdateUser, hotline.NewField(hotline.FieldData, block)))
		require.False(t, isError(reply))
		assert.Equal(t, "Renamed by UpdateUser", s.srv.AccountManager.Get("target").Name)
		assert.True(t, passwordIs("secret"))
	})

	t.Run("a real new password still changes it", func(t *testing.T) {
		reply := mod.roundTrip(newReq(hotline.TranSetUser,
			hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("target"))),
			hotline.NewField(hotline.FieldUserName, []byte("Target")),
			hotline.NewField(hotline.FieldUserPassword, hotline.Obfuscate([]byte("new-secret"))),
			hotline.NewField(hotline.FieldUserAccess, make([]byte, 8)),
		))
		require.False(t, isError(reply))
		assert.True(t, passwordIs("new-secret"))
	})
}
