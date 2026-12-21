package mobius

import (
	"encoding/binary"
	"time"

	"github.com/jhalter/hotline"
)

// HandleUserBroadcast broadcasts a message to all users on the server.
//
// Access: Broadcast (32)
//
// Fields used in the request:
//   - 101 Data  Required
//
// Fields used in the reply: None
func HandleUserBroadcast(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessBroadcast) {
		return cc.NewErrReply(t, ErrMsgNotAllowedSendBroadcast)
	}

	cc.SendAll(
		hotline.TranServerMsg,
		hotline.NewField(hotline.FieldData, t.Field(hotline.FieldData).Data),
		hotline.NewField(hotline.FieldChatOptions, []byte{0}),
	)

	return append(res, cc.NewReply(t))
}

// HandleGetClientInfoText requests user information for a specific user.
//
// Access: Get Client Info (24)
//
// Fields used in the request:
//   - 103 User ID  Required
//
// Fields used in the reply:
//   - 102 User name  User's display name
//   - 101 Data       User info text string
func HandleGetClientInfoText(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessGetClientInfo) {
		return cc.NewErrReply(t, ErrMsgNotAllowedGetClientInfo)
	}

	clientID, ok := hotline.ClientIDFromBytes(t.Field(hotline.FieldUserID).Data)
	if !ok {
		return cc.NewErrReply(t, ErrMsgInvalidUserID)
	}

	clientConn := cc.Server.ClientMgr.Get(clientID)
	if clientConn == nil {
		return cc.NewErrReply(t, ErrMsgUserNotFound)
	}

	return append(res, cc.NewReply(t,
		hotline.NewField(hotline.FieldData, []byte(clientConn.String())),
		hotline.NewField(hotline.FieldUserName, clientConn.GetUserName()),
	))
}

// HandleGetUserNameList requests the list of all users connected to the current server.
//
// Fields used in the request: None
//
// Fields used in the reply:
//   - 300 User name with info  Repeated - User information for each connected client
func HandleGetUserNameList(cc *ClientConn, t *Transaction) (res []Transaction) {
	var fields []hotline.Field
	for _, c := range cc.Server.ClientMgr.List() {
		b, err := hotline.User{
			ID:    c.ID,
			Icon:  userListInt(c.GetIcon()),
			Flags: c.GetFlags(),
			Name:  string(c.GetUserName()),
		}.MarshalBinary()
		if err != nil {
			cc.Logger.Error("get user name list: read user info", "err", err)
			return cc.NewErrReply(t, ErrMsgGetUserList)
		}

		fields = append(fields, hotline.NewField(hotline.FieldUsernameWithInfo, b))
	}

	return []Transaction{cc.NewReply(t, fields...)}
}

// HandleTranAgreed notifies the server that the user accepted the server agreement.
//
// Fields used in the request:
//   - 102 User name           Display name
//   - 104 User icon ID        User icon identifier
//   - 113 Options             Bitmap: Automatic response (4), Refuse private chat (2), Refuse private message (1)
//   - 215 Automatic response  Optional - Auto-response string if options field indicates this feature
//
// Fields used in the reply: None
func HandleTranAgreed(cc *ClientConn, t *Transaction) (res []Transaction) {
	if t.Field(hotline.FieldUserName).Data != nil {
		if cc.Authorize(hotline.AccessAnyName) {
			cc.SetUserName(t.Field(hotline.FieldUserName).Data)
		} else {
			cc.SetUserName([]byte(cc.GetAccount().Name))
		}
	}

	login := cc.GetAccount().Login
	ip := cc.IP()

	if cc.Server.Presence != nil {
		cc.Server.Presence.UserRenamed(login, "", string(cc.GetUserName()), ip)
	}

	// Ban check for nickname
	if cc.Server.BanList != nil && cc.Server.BanList.IsNicknameBanned(string(cc.GetUserName())) {
		if cc.Server.Presence != nil {
			cc.Server.Presence.UserDisconnected(login, string(cc.GetUserName()), ip)
		}
		if err := cc.Server.BanList.Add(ip, nil); err != nil {
			cc.Logger.Error("Failed to ban IP for banned nickname", "err", err)
		}
		cc.Disconnect()
		// Connection is being torn down; no reply is sent to the client.
		return res
	}

	cc.SetIcon(t.Field(hotline.FieldUserIconID).Data)

	cc.Logger.Info("Agreement accepted", "name", string(cc.GetUserName()))

	// the options field is only passed by the client versions > 1.2.3.
	var opts hotline.UserOptions
	if options := t.Field(hotline.FieldOptions).Data; len(options) >= 2 {
		opts = hotline.UserOptions(binary.BigEndian.Uint16(options))
	}

	// Check refuse private PM option
	cc.SetFlag(hotline.UserFlagRefusePM, opts.Has(hotline.UserOptRefusePM))

	// Check refuse private chat option
	cc.SetFlag(hotline.UserFlagRefusePChat, opts.Has(hotline.UserOptRefuseChat))

	// Check auto response
	if opts.Has(hotline.UserOptAutoResponse) {
		cc.SetAutoReply(t.Field(hotline.FieldAutomaticResponse).Data)
	}

	trans := cc.NotifyOthers(
		NewTransaction(
			hotline.TranNotifyChangeUser, 0,
			hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
			hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
			hotline.NewField(hotline.FieldUserIconID, cc.GetIcon()),
			hotline.NewField(hotline.FieldUserFlags, cc.FlagBytes()),
		),
	)
	res = append(res, trans...)

	if cc.Server.Config.BannerFile != "" || cc.Server.Config.BannerDirectory != "" {
		banner := cc.Banner()
		if banner.TypeCode != "" {
			fields := []hotline.Field{hotline.NewField(hotline.FieldBannerType, []byte(banner.TypeCode))}
			// For an image banner, the URL is the page that clicking it opens.
			if cc.Server.Config.BannerURL != "" {
				fields = append(fields, hotline.NewField(hotline.FieldBannerURL, []byte(cc.Server.Config.BannerURL)))
			}
			res = append(res, NewTransaction(hotline.TranServerBanner, cc.ID, fields...))
		}
	}

	res = append(res, cc.NewReply(t))

	return res
}

// HandleDisconnectUser disconnects a user from the current server.
//
// Access: Disconnect User (22)
//
// Fields used in the request:
//   - 103 User ID   Required
//   - 113 Options   Optional - Ban options
//   - 101 Data      Optional
//
// Fields used in the reply: None
func HandleDisconnectUser(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessDisconUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedDisconnectUsers)
	}

	clientID, ok := hotline.ClientIDFromBytes(t.Field(hotline.FieldUserID).Data)
	if !ok {
		return cc.NewErrReply(t, ErrMsgInvalidUserID)
	}
	clientConn := cc.Server.ClientMgr.Get(clientID)
	if clientConn == nil {
		return cc.NewErrReply(t, ErrMsgUserNotFound)
	}

	if clientConn.Authorize(hotline.AccessCannotBeDiscon) {
		return cc.NewErrReply(t, clientConn.GetAccount().Login+" is not allowed to be disconnected.")
	}

	// If FieldOptions is set, then the client IP is banned in addition to disconnected.
	// 00 01 = temporary ban
	// 00 02 = permanent ban
	if options := t.Field(hotline.FieldOptions).Data; len(options) > 1 {
		switch options[1] {
		case 1:
			banUntil := time.Now().Add(BanDuration)
			ip := clientConn.IP()

			if err := cc.Server.BanList.Add(ip, &banUntil); err != nil {
				cc.Logger.Error("Error saving ban", "err", err)
				return cc.NewErrReply(t, ErrMsgSaveBan)
			}

			// send message: "You are temporarily banned on this server"
			cc.Logger.Info("Disconnect & temporarily ban user", "username", string(clientConn.GetUserName()))

			res = append(res, NewTransaction(
				hotline.TranServerMsg,
				clientConn.ID,
				hotline.NewField(hotline.FieldData, []byte(ErrMsgTemporaryBan)),
				hotline.NewField(hotline.FieldChatOptions, []byte{0, 0}),
			))

		case 2:
			ip := clientConn.IP()

			if err := cc.Server.BanList.Add(ip, nil); err != nil {
				cc.Logger.Error("Error saving ban", "err", err)
				return cc.NewErrReply(t, ErrMsgSaveBan)
			}

			// send message: "You are permanently banned on this server"
			cc.Logger.Info("Disconnect & ban user", "username", string(clientConn.GetUserName()))

			res = append(res, NewTransaction(
				hotline.TranServerMsg,
				clientConn.ID,
				hotline.NewField(hotline.FieldData, []byte(ErrMsgPermanentBan)),
				hotline.NewField(hotline.FieldChatOptions, []byte{0, 0}),
			))
		}
	}

	go func() {
		time.Sleep(1 * time.Second)
		clientConn.Disconnect()
	}()

	return append(res, cc.NewReply(t))
}

// HandleSetClientUserInfo sets user preferences on the server.
//
// Fields used in the request:
//   - 102 User name           Optional
//   - 104 User icon ID        Optional
//   - 113 Options             Bitmap: Automatic response (4), Refuse private chat (2), Refuse private message (1)
//   - 215 Automatic response  Optional - Auto-response string if options field indicates this feature
//
// Reply is not expected.
func HandleSetClientUserInfo(cc *ClientConn, t *Transaction) (res []Transaction) {
	cc.SetIcon(t.Field(hotline.FieldUserIconID).Data)
	if cc.Authorize(hotline.AccessAnyName) {
		oldNickname := string(cc.GetUserName())
		newNickname := string(t.Field(hotline.FieldUserName).Data)
		cc.SetUserName(t.Field(hotline.FieldUserName).Data)

		login := cc.GetAccount().Login
		ip := cc.IP()

		if cc.Server.Presence != nil {
			cc.Server.Presence.UserRenamed(login, oldNickname, newNickname, ip)
		}

		// Ban check for nickname
		if cc.Server.BanList != nil && cc.Server.BanList.IsNicknameBanned(newNickname) {
			if cc.Server.Presence != nil {
				cc.Server.Presence.UserDisconnected(login, newNickname, ip)
			}
			if err := cc.Server.BanList.Add(ip, nil); err != nil {
				cc.Logger.Error("Failed to ban IP for banned nickname", "err", err)
			}
			cc.Disconnect()
			// Connection is being torn down; no reply is sent to the client.
			return res
		}
	}

	// the options field is only passed by the client versions > 1.2.3.
	options := t.Field(hotline.FieldOptions).Data
	if options != nil {
		var opts hotline.UserOptions
		if len(options) >= 2 {
			opts = hotline.UserOptions(binary.BigEndian.Uint16(options))
		}

		cc.SetFlag(hotline.UserFlagRefusePM, opts.Has(hotline.UserOptRefusePM))
		cc.SetFlag(hotline.UserFlagRefusePChat, opts.Has(hotline.UserOptRefuseChat))

		// Check auto response
		if opts.Has(hotline.UserOptAutoResponse) {
			cc.SetAutoReply(t.Field(hotline.FieldAutomaticResponse).Data)
		} else {
			cc.SetAutoReply([]byte{})
		}
	}

	for _, c := range cc.Server.ClientMgr.List() {
		res = append(res, NewTransaction(
			hotline.TranNotifyChangeUser,
			c.ID,
			hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
			hotline.NewField(hotline.FieldUserIconID, cc.GetIcon()),
			hotline.NewField(hotline.FieldUserFlags, cc.FlagBytes()),
			hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
		))
	}

	return res
}

// HandleKeepAlive responds to client keepalive messages to maintain the connection.
//
// Fields used in the request: None
//
// Fields used in the reply: None
func HandleKeepAlive(cc *ClientConn, t *Transaction) (res []Transaction) {
	res = append(res, cc.NewReply(t))

	return res
}
