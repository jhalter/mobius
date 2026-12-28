package mobius

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func accountUpdateField(t *testing.T, oldLogin, newLogin string, access hotline.AccessBitmap) hotline.Field {
	t.Helper()
	fields := []hotline.Field{
		hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte(newLogin))),
		hotline.NewField(hotline.FieldUserName, []byte("Updated account")),
		hotline.NewField(hotline.FieldUserPassword, []byte{0}),
		hotline.NewField(hotline.FieldUserAccess, access[:]),
	}
	// An edit names the old login, changed or not, as the 1.9 client's does.
	fields = append(fields, hotline.NewField(hotline.FieldData, hotline.Obfuscate([]byte(oldLogin))))
	block := make([]byte, 2)
	binary.BigEndian.PutUint16(block, uint16(len(fields)))
	for _, f := range fields {
		encoded, err := f.MarshalBinary()
		require.NoError(t, err)
		block = append(block, encoded...)
	}
	return hotline.NewField(hotline.FieldData, block)
}

func TestE2E_AccountPermissionUpdates(t *testing.T) {
	s := startE2EServer(t)
	var enabled hotline.AccessBitmap
	enabled.Set(hotline.AccessDownloadFile)
	enabled.Set(hotline.AccessDisconUser)
	enabled.Set(hotline.AccessAnyName)
	enabled.Set(hotline.AccessNoAgreement)
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("editable", "Editable", "", enabled)))
	admin := connectE2E(t, s.addr, e2eAdminLogin, e2eAdminPass)
	clients := []*e2eClient{
		connectE2ENamed(t, s.addr, "first", "editable", ""),
		connectE2ENamed(t, s.addr, "second", "EDITABLE", ""),
	}
	for _, c := range clients {
		require.False(t, isError(c.roundTrip(newReq(hotline.TranGetUserNameList))))
		c.waitFor(hotline.TranUserAccess) // Consume the initial login access notification.
	}

	list := admin.roundTrip(newReq(hotline.TranGetUserNameList))
	ids := []hotline.ClientID{findUserID(t, list, "first"), findUserID(t, list, "second")}

	for _, step := range []struct {
		name, oldLogin, newLogin string
		access                   hotline.AccessBitmap
		failLater                bool
	}{
		{"rename and revoke before a later batch error", "editable", "renamed", hotline.AccessBitmap{}, true},
		{"grant permissions and change only the login case", "renamed", "Renamed", enabled, false},
	} {
		t.Log(step.name)
		fields := []hotline.Field{accountUpdateField(t, step.oldLogin, step.newLogin, step.access)}
		if step.failLater {
			fields = append(fields, hotline.NewField(hotline.FieldData, []byte{0}))
		}
		reply := admin.roundTrip(newReq(hotline.TranUpdateUser, fields...))
		require.Equal(t, step.failLater, isError(reply))
		require.Equal(t, step.access, s.srv.AccountManager.Get(step.newLogin).Access)
		for _, c := range clients {
			reply := c.roundTrip(newReq(hotline.TranDownloadFile, hotline.NewField(hotline.FieldFileName, []byte("testfile.txt"))))
			require.Equal(t, !step.access.IsSet(hotline.AccessDownloadFile), isError(reply), "permissions must apply without reconnecting")
			update := c.waitFor(hotline.TranUserAccess)
			assert.Equal(t, step.access[:], update.Field(hotline.FieldUserAccess).Data)
		}
		for i, id := range ids {
			client := s.srv.ClientMgr.Get(id)
			assert.Equal(t, step.newLogin, client.GetAccount().Login)
			assert.Equal(t, step.access.IsSet(hotline.AccessDisconUser), client.IsFlagSet(hotline.UserFlagAdmin))
			// Without the right to a name of their own they go by the account's; given it back,
			// by the name their client asked for.
			wantName := "Updated account"
			if step.access.IsSet(hotline.AccessAnyName) {
				wantName = []string{"first", "second"}[i]
			}
			assert.Equal(t, wantName, string(client.GetUserName()))
		}
		// Updating the target account must not revoke another account's permissions.
		reply = admin.roundTrip(newReq(hotline.TranDownloadFile, hotline.NewField(hotline.FieldFileName, []byte("testfile.txt"))))
		assert.False(t, isError(reply))
	}

	// Repeating a different spelling in both fields is an edit, not a rename.
	edit := accountUpdateField(t, "RENAMED", "RENAMED", enabled)
	require.False(t, isError(admin.roundTrip(newReq(hotline.TranUpdateUser, edit))))
	assert.Equal(t, "Renamed", s.srv.AccountManager.Get("renamed").Login)
	for _, id := range ids {
		assert.Equal(t, "Renamed", s.srv.ClientMgr.Get(id).GetAccount().Login)
	}
}

type failingAccountUpdateManager struct {
	AccountManager
}

func (failingAccountUpdateManager) Update(Account, string) error {
	return errors.New("cannot persist account")
}

func TestHandleUpdateUserPreservesSessionsOnSaveFailure(t *testing.T) {
	am := emptyAccountManager(t.TempDir())
	account := Account{Login: "editable"}
	account.Access.Set(hotline.AccessDownloadFile)
	require.NoError(t, am.Create(account))
	srv, err := NewServer(WithLogger(NewTestLogger()))
	require.NoError(t, err)
	srv.AccountManager = failingAccountUpdateManager{am}
	admin := srv.NewClientConn(nopReadWriteCloser{}, "127.0.0.1:1")
	admin.Logger = srv.Logger
	admin.Account = &Account{Login: "admin"}
	admin.Account.Access.Set(hotline.AccessModifyUser)
	target := srv.NewClientConn(nopReadWriteCloser{}, "127.0.0.1:2")
	target.SetAccount(am.Get("editable"))
	srv.ClientMgr.Add(target)
	req := newReq(hotline.TranUpdateUser, accountUpdateField(t, "editable", "renamed", hotline.AccessBitmap{}))
	replies := HandleUpdateUser(admin, fromWire(req))
	require.Len(t, replies, 1)
	assert.True(t, isError(replies[0].wire()))
	assert.True(t, target.Authorize(hotline.AccessDownloadFile))
	assert.Equal(t, "editable", target.GetAccount().Login)
	assert.Equal(t, account.Access, am.Get("editable").Access)
}
