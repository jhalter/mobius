package mobius

import (
	"bytes"
	"fmt"
	"slices"
	"strings"

	"github.com/jhalter/hotline"
)

// chatLineBreaks turns every line break into the carriage return that Hotline text uses.
var chatLineBreaks = strings.NewReplacer("\r\n", "\r", "\n", "\r")

// chatUserName returns the user's name for use in a line of chat. Line breaks become spaces, so
// that a name cannot start a line of its own.
func chatUserName(cc *ClientConn) string {
	return strings.ReplaceAll(chatLineBreaks.Replace(string(cc.GetUserName())), "\r", " ")
}

// formatChat returns message as chat text, cut to LimitChatMsg bytes. Every line of it starts with
// prefix, which names the sender, so that a message cannot hold a line that seems to come from
// someone else.
func formatChat(prefix, message string) []byte {
	var out []byte
	for line := range strings.SplitSeq(chatLineBreaks.Replace(message), "\r") {
		out = append(out, '\r')
		out = append(out, prefix...)
		out = append(out, line...)
		if len(out) >= LimitChatMsg {
			// This does not handle the edge case of a string ending on a multibyte character.
			return out[:LimitChatMsg]
		}
	}
	return out
}

// HandleChatSend sends a chat message to the chat.
//
// Access: Send Chat (10)
//
// Fields used in the request:
//   - 109 Chat options  Optional - Normal (0) or alternate (1) chat message
//   - 114 Chat ID       Optional
//   - 101 Data          Chat message string
//
// Reply is not expected.
func HandleChatSend(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessSendChat) {
		return cc.NewErrReply(t, ErrMsgNotAllowedParticipateChat)
	}

	// Truncate long usernames
	// %13.13s: This means a string that is right-aligned in a field of 13 characters.
	// If the string is longer than 13 characters, it will be truncated to 13 characters.
	prefix := fmt.Sprintf("%13.13s:  ", chatUserName(cc))

	// By holding the option key, Hotline chat allows users to send /me formatted messages like:
	// *** Halcyon does stuff
	// This is indicated by the presence of the optional field FieldChatOptions set to a value of 1.
	// Most clients do not send this option for normal chat messages.
	if t.Field(hotline.FieldChatOptions).Data != nil && bytes.Equal(t.Field(hotline.FieldChatOptions).Data, []byte{0, 1}) {
		prefix = fmt.Sprintf("*** %s ", chatUserName(cc))
	}

	formattedMsg := formatChat(prefix, string(t.Field(hotline.FieldData).Data))

	// The ChatID field is used to identify messages as belonging to a private chat.
	// All clients *except* Frogblast omit this field for public chat, but Frogblast sends a value of 00 00 00 00.
	var privChatID hotline.ChatID
	if chatID := t.Field(hotline.FieldChatID).Data; chatID != nil {
		var ok bool
		if privChatID, ok = hotline.ChatIDFromBytes(chatID); !ok {
			return cc.NewErrReply(t, ErrMsgInvalidChatID)
		}
	}
	if privChatID != 0 {
		// send the message to all connected clients of the private chat
		for _, c := range cc.Server.ChatMgr.Members(privChatID) {
			res = append(res, NewTransaction(
				hotline.TranChatMsg,
				c.ID,
				hotline.NewField(hotline.FieldChatID, privChatID.Bytes()),
				hotline.NewField(hotline.FieldData, formattedMsg),
			))
		}
		return res
	}

	//cc.Server.mux.Lock()
	for _, c := range cc.Server.presentClients() {
		if c == nil || cc.GetAccount() == nil {
			continue
		}
		// Skip clients that do not have the read chat permission.
		if c.Authorize(hotline.AccessReadChat) {
			res = append(res, NewTransaction(hotline.TranChatMsg, c.ID, hotline.NewField(hotline.FieldData, formattedMsg)))
		}
	}
	//cc.Server.mux.Unlock()

	return res
}

// HandleSendInstantMsg sends an instant message to a user on the current server.
//
// Fields used in the request:
//   - 103 User ID          Target user
//   - 113 Options          myOpt_UserMessage (1), myOpt_RefuseMessage (2), myOpt_RefuseChat (3), myOpt_AutomaticResponse (4)
//   - 101 Data             Optional
//   - 214 Quoting message  Optional
//
// Fields used in the reply: None
func HandleSendInstantMsg(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessSendPrivMsg) {
		return cc.NewErrReply(t, ErrMsgNotAllowedSendPrivateMsg)
	}

	msg := t.Field(hotline.FieldData)
	userID := t.Field(hotline.FieldUserID)

	targetID, ok := hotline.ClientIDFromBytes(userID.Data)
	if !ok {
		return cc.NewErrReply(t, ErrMsgInvalidUserID)
	}

	reply := NewTransaction(
		hotline.TranServerMsg,
		targetID,
		hotline.NewField(hotline.FieldData, msg.Data),
		hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
		hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
		hotline.NewField(hotline.FieldOptions, []byte{0, 1}),
	)

	// Later versions of Hotline include the original message in the FieldQuotingMsg field so
	//  the receiving client can display both the received message and what it is in reply to
	if t.Field(hotline.FieldQuotingMsg).Data != nil {
		reply.Fields = append(reply.Fields, hotline.NewField(hotline.FieldQuotingMsg, t.Field(hotline.FieldQuotingMsg).Data))
	}

	otherClient := cc.Server.presentClient(targetID)
	if otherClient == nil {
		return cc.NewErrReply(t, ErrMsgMessageNotSent)
	}

	// Check if target user has "Refuse private messages" flag
	if otherClient.IsFlagSet(hotline.UserFlagRefusePM) {
		res = append(res,
			NewTransaction(
				hotline.TranServerMsg,
				cc.ID,
				hotline.NewField(hotline.FieldData, []byte(fmt.Sprintf(ErrMsgDoesNotAcceptTemplate, string(otherClient.GetUserName()), "private messages"))),
				hotline.NewField(hotline.FieldUserName, otherClient.GetUserName()),
				hotline.NewField(hotline.FieldUserID, otherClient.ID.Bytes()),
				hotline.NewField(hotline.FieldOptions, []byte{0, 2}),
			),
		)
	} else {
		res = append(res, reply)
	}

	return append(append(res, cc.autoReplyFrom(otherClient)...), cc.NewReply(t))
}

// autoReplyFrom returns the message that tells cc of the other user's automatic response, if they
// have one. Original servers send it for private messages and for invitations to a chat.
func (cc *ClientConn) autoReplyFrom(other *ClientConn) []Transaction {
	text := other.GetAutoReply()
	if len(text) == 0 {
		return nil
	}
	return []Transaction{NewTransaction(
		hotline.TranServerMsg,
		cc.ID,
		hotline.NewField(hotline.FieldData, text),
		hotline.NewField(hotline.FieldUserName, other.GetUserName()),
		hotline.NewField(hotline.FieldUserID, other.ID.Bytes()),
		hotline.NewField(hotline.FieldOptions, []byte{0, 4}), // myOpt_AutomaticResponse
	)}
}

// HandleInviteNewChat invites users to a new chat.
//
// Fields used in the request:
//   - 103 User ID  Optional - User IDs to invite
//
// Fields used in the reply:
//   - 103 User ID       Inviting user's ID
//   - 104 User icon ID  Inviting user's icon
//   - 112 User flags    Inviting user's flags
//   - 102 User name     Inviting user's name
//   - 114 Chat ID       New chat room identifier
func HandleInviteNewChat(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessOpenChat) {
		return cc.NewErrReply(t, ErrMsgNotAllowedRequestPrivateChat)
	}

	// Client to Invite
	targetID, ok := hotline.ClientIDFromBytes(t.Field(hotline.FieldUserID).Data)
	if !ok {
		return cc.NewErrReply(t, ErrMsgInvalidUserID)
	}

	// Check if target user has "Refuse private chat" flag
	targetClient := cc.Server.presentClient(targetID)
	if targetClient == nil {
		return cc.NewErrReply(t, ErrMsgUserNotFound)
	}

	// Create a new chat with self as initial member.
	newChatID := cc.Server.ChatMgr.New(cc)

	if targetClient.IsFlagSet(hotline.UserFlagRefusePChat) {
		res = append(res,
			NewTransaction(
				hotline.TranServerMsg,
				cc.ID,
				hotline.NewField(hotline.FieldData, []byte(fmt.Sprintf(ErrMsgDoesNotAcceptTemplate, string(targetClient.GetUserName()), "private chats"))),
				hotline.NewField(hotline.FieldUserName, targetClient.GetUserName()),
				hotline.NewField(hotline.FieldUserID, targetClient.ID.Bytes()),
				hotline.NewField(hotline.FieldOptions, []byte{0, 2}),
			),
		)
	} else {
		res = append(res,
			NewTransaction(
				hotline.TranInviteToChat,
				targetID,
				hotline.NewField(hotline.FieldChatID, newChatID.Bytes()),
				hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
				hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
			),
		)
	}

	res = append(res, cc.autoReplyFrom(targetClient)...)

	return append(
		res,
		cc.NewReply(t,
			hotline.NewField(hotline.FieldChatID, newChatID.Bytes()),
			hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
			hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
			hotline.NewField(hotline.FieldUserIconID, cc.GetIcon()),
			hotline.NewField(hotline.FieldUserFlags, cc.FlagBytes()),
		),
	)
}

// HandleInviteToChat invites a user to an existing chat.
//
// Fields used in the request:
//   - 103 User ID  Required - User to invite
//   - 114 Chat ID  Required
//
// Reply is not expected.
func HandleInviteToChat(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessOpenChat) {
		return cc.NewErrReply(t, ErrMsgNotAllowedRequestPrivateChat)
	}

	// Client to Invite
	targetID, ok := hotline.ClientIDFromBytes(t.Field(hotline.FieldUserID).Data)
	if !ok {
		return cc.NewErrReply(t, ErrMsgInvalidUserID)
	}
	chatID := t.Field(hotline.FieldChatID).Data

	targetClient := cc.Server.presentClient(targetID)
	if targetClient == nil {
		return cc.NewErrReply(t, ErrMsgUserNotFound)
	}

	// Honour "Refuse private chat" as HandleInviteNewChat does: tell the inviter instead.
	if targetClient.IsFlagSet(hotline.UserFlagRefusePChat) {
		res = append(res,
			NewTransaction(
				hotline.TranServerMsg,
				cc.ID,
				hotline.NewField(hotline.FieldData, []byte(fmt.Sprintf(ErrMsgDoesNotAcceptTemplate, string(targetClient.GetUserName()), "private chats"))),
				hotline.NewField(hotline.FieldUserName, targetClient.GetUserName()),
				hotline.NewField(hotline.FieldUserID, targetClient.ID.Bytes()),
				hotline.NewField(hotline.FieldOptions, []byte{0, 2}),
			),
		)
	} else {
		res = append(res,
			NewTransaction(
				hotline.TranInviteToChat,
				targetID,
				hotline.NewField(hotline.FieldChatID, chatID),
				hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
				hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
			),
		)
	}

	res = append(res, cc.autoReplyFrom(targetClient)...)

	return append(res,
		cc.NewReply(
			t,
			hotline.NewField(hotline.FieldChatID, chatID),
			hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
			hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
			hotline.NewField(hotline.FieldUserIconID, cc.GetIcon()),
			hotline.NewField(hotline.FieldUserFlags, cc.FlagBytes()),
		),
	)
}

// HandleRejectChatInvite rejects an invitation to join a chat.
//
// Fields used in the request:
//   - 114 Chat ID  Required
//
// Reply is not expected.
func HandleRejectChatInvite(cc *ClientConn, t *Transaction) (res []Transaction) {
	chatID, ok := hotline.ChatIDFromBytes(t.Field(hotline.FieldChatID).Data)
	if !ok {
		cc.Logger.Error("reject chat invite: invalid chat ID")
		return res
	}

	for _, c := range cc.Server.ChatMgr.Members(chatID) {
		res = append(res,
			NewTransaction(
				hotline.TranChatMsg,
				c.ID,
				hotline.NewField(hotline.FieldChatID, chatID.Bytes()),
				hotline.NewField(hotline.FieldData, fmt.Appendf(nil, "\r<<< \"%s\" declined invitation to chat >>>", chatUserName(cc))),
			),
		)
	}

	return res
}

// HandleJoinChat joins a chat.
//
// Fields used in the request:
//   - 114 Chat ID  Required
//
// Fields used in the reply:
//   - 115 Chat subject         Current chat room subject
//   - 300 User name with info  Repeated - User information for each chat member
func HandleJoinChat(cc *ClientConn, t *Transaction) (res []Transaction) {
	chatID, ok := hotline.ChatIDFromBytes(t.Field(hotline.FieldChatID).Data)
	if !ok {
		return cc.NewErrReply(t, ErrMsgInvalidChatID)
	}

	members := cc.Server.ChatMgr.Members(chatID)
	if !cc.Server.ChatMgr.Join(chatID, cc) {
		return cc.NewErrReply(t, ErrMsgChatClosed)
	}

	// Send TranNotifyChatChangeUser to the members who were already in the chat to inform of new user.
	// A member who joins again only gets the reply.
	if slices.ContainsFunc(members, cc.isSameClient) {
		members = nil
	}
	for _, c := range members {
		res = append(res,
			NewTransaction(
				hotline.TranNotifyChatChangeUser,
				c.ID,
				hotline.NewField(hotline.FieldChatID, chatID.Bytes()),
				hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
				hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
				hotline.NewField(hotline.FieldUserIconID, cc.GetIcon()),
				hotline.NewField(hotline.FieldUserFlags, cc.FlagBytes()),
			),
		)
	}

	subject := cc.Server.ChatMgr.GetSubject(chatID)

	replyFields := []hotline.Field{hotline.NewField(hotline.FieldChatSubject, []byte(subject))}
	for _, c := range cc.Server.ChatMgr.Members(chatID) {
		b, err := hotline.User{
			ID:    c.ID,
			Icon:  userListInt(c.GetIcon()),
			Flags: c.GetFlags(),
			Name:  string(c.GetUserName()),
		}.MarshalBinary()
		if err != nil {
			cc.Logger.Error("join chat: read member info", "err", err)
			return cc.NewErrReply(t, ErrMsgJoinChat)
		}
		replyFields = append(replyFields, hotline.NewField(hotline.FieldUsernameWithInfo, b))
	}

	return append(res, cc.NewReply(t, replyFields...))
}

// HandleLeaveChat leaves a chat.
//
// Fields used in the request:
//   - 114 Chat ID  Required
//
// Reply is not expected.
func HandleLeaveChat(cc *ClientConn, t *Transaction) (res []Transaction) {
	chatID, ok := hotline.ChatIDFromBytes(t.Field(hotline.FieldChatID).Data)
	if !ok {
		cc.Logger.Error("leave chat: invalid chat ID")
		return res
	}

	members := cc.Server.ChatMgr.Members(chatID)
	if !slices.ContainsFunc(members, cc.isSameClient) {
		return res // Members would be told that someone who was never there has left.
	}
	cc.Server.ChatMgr.Leave(chatID, cc.ID)

	// Notify the remaining members of the private chat that the user has left
	return chatLeftNotices(chatID, cc.ID, slices.DeleteFunc(members, cc.isSameClient))
}

// chatLeftNotices tells members that the user with ID leaver has left a private chat.
func chatLeftNotices(chatID hotline.ChatID, leaver hotline.ClientID, members []*ClientConn) (res []Transaction) {
	for _, c := range members {
		res = append(res,
			NewTransaction(
				hotline.TranNotifyChatDeleteUser,
				c.ID,
				hotline.NewField(hotline.FieldChatID, chatID.Bytes()),
				hotline.NewField(hotline.FieldUserID, leaver.Bytes()),
			),
		)
	}
	return res
}

// HandleSetChatSubject sets the chat subject for a chat.
//
// Fields used in the request:
//   - 114 Chat ID       Required
//   - 115 Chat subject  Required - Chat subject string
//
// Reply is not expected.
func HandleSetChatSubject(cc *ClientConn, t *Transaction) (res []Transaction) {
	chatID, ok := hotline.ChatIDFromBytes(t.Field(hotline.FieldChatID).Data)
	if !ok {
		cc.Logger.Error("set chat subject: invalid chat ID")
		return res
	}

	cc.Server.ChatMgr.SetSubject(chatID, string(t.Field(hotline.FieldChatSubject).Data))

	// Notify chat members of new subject.
	for _, c := range cc.Server.ChatMgr.Members(chatID) {
		res = append(res,
			NewTransaction(
				hotline.TranNotifyChatSubject,
				c.ID,
				hotline.NewField(hotline.FieldChatID, chatID.Bytes()),
				hotline.NewField(hotline.FieldChatSubject, t.Field(hotline.FieldChatSubject).Data),
			),
		)
	}

	return res
}
