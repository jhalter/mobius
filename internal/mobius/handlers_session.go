package mobius

import (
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
		return cc.NewErrReply(t, ErrMsgNotAllowedBroadcast)
	}

	res = append(res, cc.NewReply(t))
	// As on Hotline Server 1.9.1, the text is cut as a private message's is, and nothing is sent
	// for no text.
	text := cutText(t.Field(hotline.FieldData).Data, maxPrivateMessageLen)
	if len(text) == 0 {
		return res
	}

	// 1.9.1 passes the broadcast on as 355, with the sender's ID and name, to everyone but the
	// sender. A client that logged in without a version is of the 1.2.3 kind, whose own server
	// has no 355: it is sent the server message that it can show.
	for _, c := range cc.Server.presentClients() {
		switch {
		case c == cc:
		case c.Version == nil:
			res = append(res, NewTransaction(hotline.TranServerMsg, c.ID,
				hotline.NewField(hotline.FieldData, text),
				hotline.NewField(hotline.FieldChatOptions, []byte{0}),
			))
		default:
			res = append(res, NewTransaction(hotline.TranUserBroadcast, c.ID,
				hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
				hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
				hotline.NewField(hotline.FieldData, text),
			))
		}
	}
	return res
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
		return cc.NewErrReply(t, ErrMsgClientInfoNotFound)
	}

	clientConn := cc.Server.ClientMgr.Get(clientID)
	if clientConn == nil {
		return cc.NewErrReply(t, ErrMsgClientInfoNotFound)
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
//   - 300 User name with info  Repeated - User information for each present user
func HandleGetUserNameList(cc *ClientConn, t *Transaction) (res []Transaction) {
	var fields []hotline.Field
	for _, c := range cc.Server.presentClients() {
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
	if !cc.takeAgreement() {
		return cc.NewErrReply(t, ErrMsgUnknownTransaction)
	}

	sentName := t.Field(hotline.FieldUserName).Data
	if sentName != nil {
		cc.askName(sentName)
		if cc.Authorize(hotline.AccessAnyName) {
			cc.SetUserName(nickname(sentName))
		} else {
			cc.SetUserName(nickname([]byte(cc.GetAccount().Name)))
		}
	}

	login := cc.GetAccount().Login
	ip := cc.IP()

	if cc.Server.Presence != nil {
		cc.Server.Presence.UserRenamed(login, "", string(cc.GetUserName()), ip)
	}

	// Ban check for nickname
	if cc.nicknameBanned(sentName) {
		if cc.Server.Presence != nil {
			cc.Server.Presence.UserDisconnected(login, string(cc.GetUserName()), ip)
		}
		if err := cc.Server.BanList.Add(ip, nil); err != nil {
			cc.Logger.Error("Failed to ban IP for banned nickname", "err", err)
		}
		cc.dismissBanned()
		return res // Nobody is left to reply to.
	}

	cc.SetIcon(t.Field(hotline.FieldUserIconID).Data)

	cc.Logger.Info("Agreement accepted", "name", string(cc.GetUserName()))

	// the options field is only passed by the client versions > 1.2.3.
	opts := hotline.UserOptions(fieldNumber(t.Field(hotline.FieldOptions).Data))

	// Check refuse private PM option
	cc.SetFlag(hotline.UserFlagRefusePM, opts.IsSet(hotline.UserOptRefusePM))

	// Check refuse private chat option
	cc.SetFlag(hotline.UserFlagRefusePChat, opts.IsSet(hotline.UserOptRefuseChat))

	// Check auto response
	cc.SetAutoReply(autoReplyText(opts, t.Field(hotline.FieldAutomaticResponse).Data))

	cc.arrive()

	// As on the original servers: the reply first, then the access the client was not sent at
	// login, and then word of the user to everyone else.
	res = append(res,
		cc.NewReply(t),
		NewTransaction(hotline.TranUserAccess, cc.ID, hotline.NewField(hotline.FieldUserAccess, cc.AccessBytes())),
	)

	if banner := cc.Banner(); banner.TypeCode != "" {
		fields := []hotline.Field{hotline.NewField(hotline.FieldBannerType, []byte(banner.TypeCode))}
		// For an image banner, the URL is the page that clicking it opens.
		if banner.URL != "" {
			fields = append(fields, hotline.NewField(hotline.FieldBannerURL, []byte(banner.URL)))
		}
		res = append(res, NewTransaction(hotline.TranServerBanner, cc.ID, fields...))
	}

	res = append(res, cc.NotifyOthers(
		NewTransaction(
			hotline.TranNotifyChangeUser, 0,
			hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
			hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
			hotline.NewField(hotline.FieldUserIconID, cc.GetIcon()),
			hotline.NewField(hotline.FieldUserFlags, cc.FlagBytes()),
		),
	)...)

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

	clientID, _ := hotline.ClientIDFromBytes(t.Field(hotline.FieldUserID).Data)
	clientConn := cc.Server.ClientMgr.Get(clientID)
	if clientConn == nil {
		// As in the original server, a user who is gone already counts as disconnected.
		return append(res, cc.NewReply(t))
	}

	if clientConn.Authorize(hotline.AccessCannotBeDiscon) {
		return cc.NewErrReply(t, cc.errText(ErrMsgUserProtectedTemplate, string(clientConn.GetUserName())))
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

			cc.Logger.Info("Disconnect & temporarily ban user", "username", string(clientConn.GetUserName()))

			res = append(res, NewTransaction(
				hotline.TranServerMsg,
				clientConn.ID,
				hotline.NewField(hotline.FieldData, []byte(ErrMsgTemporaryBan)),
			))

		case 2:
			ip := clientConn.IP()

			if err := cc.Server.BanList.Add(ip, nil); err != nil {
				cc.Logger.Error("Error saving ban", "err", err)
				return cc.NewErrReply(t, ErrMsgSaveBan)
			}

			cc.Logger.Info("Disconnect & ban user", "username", string(clientConn.GetUserName()))

			res = append(res, NewTransaction(
				hotline.TranServerMsg,
				clientConn.ID,
				hotline.NewField(hotline.FieldData, []byte(ErrMsgPermanentBan)),
			))
		}
	}

	go func() {
		time.Sleep(1 * time.Second)
		clientConn.Disconnect()
	}()

	// As on the original server, a user who disconnects himself gets no reply.
	if clientConn.ID == cc.ID {
		return res
	}

	return append(res, cc.NewReply(t))
}

// autoReplyText returns the automatic response a client asks for with its options: none unless
// the option is set, and the original servers' own text if the client gave none.
func autoReplyText(opts hotline.UserOptions, text []byte) []byte {
	if !opts.IsSet(hotline.UserOptAutoResponse) {
		return nil
	}
	if len(text) == 0 {
		return []byte(defaultAutoReply)
	}
	return text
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
	// A request without a name, such as one that only changes the icon, keeps the current name.
	if name := t.Field(hotline.FieldUserName).Data; name != nil {
		cc.askName(name)
	}
	if name := t.Field(hotline.FieldUserName).Data; name != nil && cc.Authorize(hotline.AccessAnyName) {
		oldNickname := string(cc.GetUserName())
		cc.SetUserName(nickname(name))
		newNickname := string(cc.GetUserName())

		login := cc.GetAccount().Login
		ip := cc.IP()

		if cc.Server.Presence != nil {
			cc.Server.Presence.UserRenamed(login, oldNickname, newNickname, ip)
		}

		// Ban check for nickname
		if cc.nicknameBanned(name) {
			if cc.Server.Presence != nil {
				cc.Server.Presence.UserDisconnected(login, newNickname, ip)
			}
			if err := cc.Server.BanList.Add(ip, nil); err != nil {
				cc.Logger.Error("Failed to ban IP for banned nickname", "err", err)
			}
			cc.SetUserName([]byte(oldNickname)) // others never get to see the banned one
			cc.dismissBanned()
			return res // Nobody is left to reply to.
		}
	}

	// The options field is only passed by client versions > 1.2.3. As on the original servers, a
	// request without it turns the refusals and the automatic response off.
	opts := hotline.UserOptions(fieldNumber(t.Field(hotline.FieldOptions).Data))
	cc.SetFlag(hotline.UserFlagRefusePM, opts.IsSet(hotline.UserOptRefusePM))
	cc.SetFlag(hotline.UserFlagRefusePChat, opts.IsSet(hotline.UserOptRefuseChat))
	cc.SetAutoReply(autoReplyText(opts, t.Field(hotline.FieldAutomaticResponse).Data))

	for _, c := range cc.Server.presentClients() {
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
