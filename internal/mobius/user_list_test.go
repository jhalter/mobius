package mobius

import (
	"path/filepath"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestE2E_HideFromUserList(t *testing.T) {
	s := startE2EServer(t)
	guest := s.srv.AccountManager.Get("guest")
	guest.HideFromUserList = true
	guest.Access.Set(hotline.AccessShowInList) // The legacy bit has no say in this setting.
	require.NoError(t, s.srv.AccountManager.Update(*guest, guest.Login))

	alice := connectE2ENamed(t, s.addr, "Alice", e2eAdminLogin, e2eAdminPass)
	aliceID := findUserID(t, alice.roundTrip(newReq(hotline.TranGetUserNameList)), "Alice")

	// Both ways of logging in must be quiet, even with two sessions on the same account.
	bot := connectE2ENamed(t, s.addr, "Bot", "guest", "")
	other := connectWaiting(t, s)
	require.False(t, isError(other.roundTrip(newReq(hotline.TranAgreed,
		hotline.NewField(hotline.FieldUserName, []byte("Other"))))))
	other.waiting = false
	for _, c := range []*e2eClient{alice, bot, other} {
		require.Equal(t, []string{"Alice"}, userNames(t, c))
		require.Empty(t, c.received())
	}
	require.Len(t, s.srv.presentClients(), 3)

	// Hidden sessions hear other users' updates and chat. Messages they send identify them,
	// and the recipient can reply using the sender ID.
	require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranSetClientUserInfo,
		hotline.NewField(hotline.FieldUserIconID, []byte{0, 7}))))
	for _, c := range []*e2eClient{alice, bot, other} {
		change := c.waitFor(hotline.TranNotifyChangeUser)
		assert.Equal(t, aliceID.Bytes(), change.Field(hotline.FieldUserID).Data)
	}
	require.NoError(t, alice.client.Send(t.Context(), newReq(hotline.TranChatSend,
		hotline.NewField(hotline.FieldData, []byte("hello")))))
	alice.waitFor(hotline.TranChatMsg)
	chat := bot.waitFor(hotline.TranChatMsg)
	assert.Contains(t, string(chat.Field(hotline.FieldData).Data), "hello")

	require.NoError(t, bot.client.Send(t.Context(), newReq(hotline.TranSetClientUserInfo,
		hotline.NewField(hotline.FieldUserName, []byte("Helper")),
		hotline.NewField(hotline.FieldUserIconID, []byte{0, 8}))))
	require.False(t, isError(bot.roundTrip(newReq(hotline.TranSendInstantMsg,
		hotline.NewField(hotline.FieldUserID, aliceID.Bytes()), hotline.NewField(hotline.FieldData, []byte("hi"))))))
	msg := alice.waitFor(hotline.TranServerMsg)
	assert.Equal(t, "Helper", string(msg.Field(hotline.FieldUserName).Data))
	require.False(t, isError(alice.roundTrip(newReq(hotline.TranSendInstantMsg,
		*msg.Field(hotline.FieldUserID), hotline.NewField(hotline.FieldData, []byte("thanks"))))))
	reply := bot.waitFor(hotline.TranServerMsg)
	assert.Equal(t, "thanks", string(reply.Field(hotline.FieldData).Data))

	// Editing the account through a Hotline client must preserve the setting on disk and
	// update both sessions without introducing them to the user list.
	require.False(t, isError(alice.roundTrip(newReq(hotline.TranUpdateUser,
		accountUpdateField(t, "guest", "service", hotline.AccessBitmap{})))))
	accounts, err := NewYAMLAccountManager(filepath.Join(s.cfgDir, "Users"))
	require.NoError(t, err)
	require.True(t, accounts.Get("service").HideFromUserList)
	assert.Equal(t, []string{"Alice"}, userNames(t, alice))
	for _, c := range s.srv.ClientMgr.List() {
		if c.ID != aliceID {
			require.Equal(t, "service", c.GetAccount().Login)
			c.Disconnect()
		}
	}
	assert.Empty(t, alice.received(), "no change or departure for either hidden session")
}

func TestHideFromUserListAwayAndTracker(t *testing.T) {
	tracker := &MockTrackerRegistrar{}
	s, err := NewServer(WithConfig(Config{EnableTrackerRegistration: true, Trackers: []string{"tracker"}}),
		WithLogger(NewTestLogger()), WithTrackerRegistrar(tracker))
	require.NoError(t, err)
	peer := &ClientConn{Server: s, Account: &Account{}}
	bot := &ClientConn{Server: s, Account: &Account{HideFromUserList: true}}
	s.ClientMgr.Add(peer)
	s.ClientMgr.Add(bot)
	s.registerWithAllTrackers()
	require.Len(t, tracker.RegisterCalls, 1)
	assert.Equal(t, uint16(1), tracker.RegisterCalls[0].Registration.UserCount)

	require.True(t, bot.incrementIdleTime(userIdleSeconds+1))
	bot.notifyAwayChange()
	require.True(t, bot.clearIdleAndAway())
	bot.notifyAwayChange()
	assert.Empty(t, peer.sendCh)
}
