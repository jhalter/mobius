package mobius

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateLogin(t *testing.T) {
	longest := strings.Repeat("a", maxLoginLength)
	for _, login := range []string{"guest", "Jeff Halter", "user.name", "ünïcode", longest} {
		assert.NoError(t, ValidateLogin(login), "%q", login)
	}
	for _, login := range []string{
		"", ".", "..", "../config", "a/b", `..\config`, `a\b`, "admin:stream",
		"nul\x00byte", "tab\tname", " leading", "trailing ", longest + "a",
	} {
		assert.ErrorIs(t, ValidateLogin(login), ErrInvalidLogin, "%q", login)
	}
}

// A client with account maintenance rights must not be able to act beyond its own access.
func TestE2E_AccountMaintenanceCannotEscalate(t *testing.T) {
	s := startE2EServer(t)

	var modAccess hotline.AccessBitmap
	for _, bit := range []hotline.Access{hotline.AccessModifyUser, hotline.AccessDeleteUser, hotline.AccessCreateUser, hotline.AccessOpenUser, hotline.AccessNoAgreement} {
		modAccess.Set(bit)
	}
	modPass := "mod-pw"
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("mod", "Moderator", string(hotline.Obfuscate([]byte(modPass))), modAccess)))
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("weak", "Weak", "", hotline.AccessBitmap{})))

	adminFile := filepath.Join(s.cfgDir, "Users", e2eAdminLogin+".yaml")
	adminBefore, err := os.ReadFile(adminFile)
	require.NoError(t, err)
	configFile := filepath.Join(s.cfgDir, "config.yaml")
	configBefore, err := os.ReadFile(configFile)
	require.NoError(t, err)

	mod := connectE2E(t, s.addr, "mod", modPass)

	var everything hotline.AccessBitmap
	for i := hotline.Access(0); i <= hotline.AccessSendPrivMsg; i++ {
		everything.Set(i)
	}
	setUser := func(login string, access hotline.AccessBitmap, password []byte) hotline.Transaction {
		return mod.roundTrip(newReq(hotline.TranSetUser,
			hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte(login))),
			hotline.NewField(hotline.FieldUserName, []byte(login)),
			hotline.NewField(hotline.FieldUserPassword, password),
			hotline.NewField(hotline.FieldUserAccess, access[:]),
		))
	}
	updateUser := func(oldLogin, newLogin string, access hotline.AccessBitmap) hotline.Transaction {
		return mod.roundTrip(newReq(hotline.TranUpdateUser, accountUpdateField(t, oldLogin, newLogin, access)))
	}
	unchanged := []byte{0}

	t.Run("SetUser cannot grant the caller new access", func(t *testing.T) {
		assert.True(t, isError(setUser("mod", everything, unchanged)))
		assert.Equal(t, modAccess, s.srv.AccountManager.Get("mod").Access)
		for _, c := range s.srv.ClientMgr.List() {
			assert.False(t, c.Authorize(hotline.AccessDisconUser), "the live session must not gain access")
		}
	})

	t.Run("UpdateUser cannot grant the caller new access", func(t *testing.T) {
		assert.True(t, isError(updateUser("mod", "mod", everything)))
		assert.Equal(t, modAccess, s.srv.AccountManager.Get("mod").Access)
	})

	t.Run("SetUser cannot grant a weaker account access the caller lacks", func(t *testing.T) {
		var download hotline.AccessBitmap
		download.Set(hotline.AccessDownloadFile)
		assert.True(t, isError(setUser("weak", download, unchanged)))
		assert.Equal(t, hotline.AccessBitmap{}, s.srv.AccountManager.Get("weak").Access)
	})

	t.Run("cannot change a more privileged account's password", func(t *testing.T) {
		assert.True(t, isError(setUser(e2eAdminLogin, everything, []byte("pwned"))))
		assert.True(t, isError(updateUser(e2eAdminLogin, e2eAdminLogin, hotline.AccessBitmap{})))
		after, err := os.ReadFile(adminFile)
		require.NoError(t, err)
		assert.Equal(t, adminBefore, after)
	})

	t.Run("cannot delete a more privileged account", func(t *testing.T) {
		reply := mod.roundTrip(newReq(hotline.TranDeleteUser,
			hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte(e2eAdminLogin)))))
		assert.True(t, isError(reply))

		deleteBlock := []byte{0x00, 0x01, 0x00, 0x65}
		encoded := hotline.Obfuscate([]byte(e2eAdminLogin))
		deleteBlock = append(deleteBlock, 0x00, byte(len(encoded)))
		deleteBlock = append(deleteBlock, encoded...)
		reply = mod.roundTrip(newReq(hotline.TranUpdateUser, hotline.NewField(hotline.FieldData, deleteBlock)))
		assert.True(t, isError(reply))

		assert.NotNil(t, s.srv.AccountManager.Get(e2eAdminLogin))
		_, err := os.Stat(adminFile)
		assert.NoError(t, err)
	})

	t.Run("cannot rename onto an existing login", func(t *testing.T) {
		for _, target := range []string{e2eAdminLogin, "E2E-Admin"} {
			assert.True(t, isError(updateUser("weak", target, hotline.AccessBitmap{})), target)
		}
		after, err := os.ReadFile(adminFile)
		require.NoError(t, err)
		assert.Equal(t, adminBefore, after)
		assert.NotNil(t, s.srv.AccountManager.Get("weak"))
	})

	t.Run("cannot rename or create outside the Users directory", func(t *testing.T) {
		for _, target := range []string{"../config", `..\config`, "a/b"} {
			assert.True(t, isError(updateUser("weak", target, hotline.AccessBitmap{})), target)
			reply := mod.roundTrip(newReq(hotline.TranNewUser,
				hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte(target))),
				hotline.NewField(hotline.FieldUserName, []byte("x")),
				hotline.NewField(hotline.FieldUserPassword, []byte("x")),
				hotline.NewField(hotline.FieldUserAccess, make([]byte, 8)),
			))
			assert.True(t, isError(reply), target)
		}
		after, err := os.ReadFile(configFile)
		require.NoError(t, err)
		assert.Equal(t, configBefore, after)
	})

	t.Run("can still manage weaker accounts within its own access", func(t *testing.T) {
		var openUser hotline.AccessBitmap
		openUser.Set(hotline.AccessOpenUser)
		assert.False(t, isError(setUser("weak", openUser, unchanged)))
		assert.Equal(t, openUser, s.srv.AccountManager.Get("weak").Access)

		// A case-only rename refers to the same account and is allowed on every file system.
		assert.False(t, isError(updateUser("weak", "Weak", openUser)))
		// Either spelling finds the account, which is kept under the new one.
		require.NotNil(t, s.srv.AccountManager.Get("weak"))
		assert.Equal(t, "Weak", s.srv.AccountManager.Get("weak").Login)
		assert.NotNil(t, s.srv.AccountManager.Get("Weak"))

		reply := mod.roundTrip(newReq(hotline.TranDeleteUser,
			hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("Weak")))))
		assert.False(t, isError(reply))
		assert.Nil(t, s.srv.AccountManager.Get("Weak"))
	})

	t.Run("can lower its own access", func(t *testing.T) {
		var lowered hotline.AccessBitmap
		lowered.Set(hotline.AccessModifyUser)
		lowered.Set(hotline.AccessNoAgreement)
		assert.False(t, isError(setUser("mod", lowered, unchanged)))
		assert.Equal(t, lowered, s.srv.AccountManager.Get("mod").Access)
	})
}

func TestYAMLAccountManager_RenameSafety(t *testing.T) {
	dir := t.TempDir()
	copyTestFiles(t, "test/config/Users", dir)
	am, err := NewYAMLAccountManager(dir)
	require.NoError(t, err)

	admin := am.Get("admin")
	require.NotNil(t, admin)
	adminBefore, err := os.ReadFile(filepath.Join(dir, "admin.yaml"))
	require.NoError(t, err)

	guest := *am.Get("guest")
	assert.ErrorIs(t, am.Update(guest, "admin"), ErrAccountExists)
	assert.ErrorIs(t, am.Update(guest, "ADMIN"), ErrAccountExists)
	assert.ErrorIs(t, am.Update(guest, "../escaped"), ErrInvalidLogin)
	assert.ErrorIs(t, am.Create(*NewAccount("Admin", "", "", hotline.AccessBitmap{})), ErrAccountExists)
	assert.ErrorIs(t, am.Create(*NewAccount("../escaped", "", "", hotline.AccessBitmap{})), ErrInvalidLogin)

	after, err := os.ReadFile(filepath.Join(dir, "admin.yaml"))
	require.NoError(t, err)
	assert.Equal(t, adminBefore, after)
	_, err = os.Stat(filepath.Join(filepath.Dir(dir), "escaped.yaml"))
	assert.ErrorIs(t, err, os.ErrNotExist)

	// An account deleted after a caller read it must not be recreated by a stale update.
	require.NoError(t, am.Delete("guest"))
	assert.ErrorIs(t, am.Update(guest, "guest"), ErrAccountNotFound)
	_, err = os.Stat(filepath.Join(dir, "guest.yaml"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}
