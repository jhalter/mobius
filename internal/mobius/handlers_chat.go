package mobius

import (
	"encoding/binary"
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

// membersIfJoined returns the members of a private chat only if cc is one of them.
func (cc *ClientConn) membersIfJoined(id hotline.ChatID) []*ClientConn {
	members := cc.Server.ChatMgr.Members(id)
	if !slices.ContainsFunc(members, cc.isSameClient) {
		return nil
	}
	return members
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
		// As the original servers do: a message from the server, and no reply, since a client
		// expects none to a line of chat.
		return []Transaction{NewTransaction(hotline.TranServerMsg, cc.ID,
			hotline.NewField(hotline.FieldChatOptions, []byte{0, 1}),
			hotline.NewField(hotline.FieldData, []byte(ErrMsgNotAllowedParticipateChat)),
		)}
	}

	// Truncate long usernames
	// %13.13s: This means a string that is right-aligned in a field of 13 characters.
	// If the string is longer than 13 characters, it will be truncated to 13 characters.
	prefix := fmt.Sprintf("%13.13s:  ", chatUserName(cc))

	// By holding the option key, Hotline chat allows users to send /me formatted messages like:
	// *** Halcyon does stuff
	// This is indicated by the presence of the optional field FieldChatOptions set to a value of 1.
	// Most clients do not send this option for normal chat messages.
	// The option counts in one, two or four bytes, as on the original servers.
	if fieldNumber(t.Field(hotline.FieldChatOptions).Data) == 1 {
		prefix = fmt.Sprintf(" *** %s ", chatUserName(cc))
	}

	formattedMsg := formatChat(prefix, string(t.Field(hotline.FieldData).Data))

	// The ChatID field is used to identify messages as belonging to a private chat.
	// All clients *except* Frogblast omit this field for public chat, but Frogblast sends a value of 00 00 00 00.
	var privChatID hotline.ChatID
	// An empty field is public chat too, as on the original servers.
	if chatID := t.Field(hotline.FieldChatID).Data; len(chatID) > 0 {
		var ok bool
		if privChatID, ok = chatIDFrom(chatID); !ok {
			return cc.NewErrReply(t, ErrMsgInvalidChatID)
		}
	}
	if privChatID != 0 {
		// Send the message to the members of the private chat who may read chat.
		for _, c := range cc.membersIfJoined(privChatID) {
			if !c.Authorize(hotline.AccessReadChat) {
				continue
			}
			// Hotline Server 1.9.1 writes the line before the chat ID.
			res = append(res, NewTransaction(
				hotline.TranChatMsg,
				c.ID,
				hotline.NewField(hotline.FieldData, formattedMsg),
				hotline.NewField(hotline.FieldChatID, privChatID.Bytes()),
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

	// Of several user IDs the original servers take the last.
	var targetID hotline.ClientID
	found := false
	for _, f := range t.Fields {
		if f.Type == hotline.FieldUserID {
			targetID, found = userIDFrom(f.Data)
		}
	}
	if !found {
		return cc.NewErrReply(t, ErrMsgMessageNotSent)
	}
	other := cc.Server.presentClient(targetID)
	if other == nil {
		return cc.NewErrReply(t, ErrMsgMessageNotSent)
	}

	// 113 Options says what kind of message this is, and goes to the other user as it came: 1 for
	// a user's message, 2 and 3 for a client's own "does not accept" notices, whose text the
	// server writes, and 4 for a client's automatic answer.
	kind := fieldNumber(t.Field(hotline.FieldOptions).Data)
	text := cutText(t.Field(hotline.FieldData).Data, maxPrivateMessageLen)
	switch kind {
	case optRefuseMessage:
		text = fmt.Appendf(nil, ErrMsgDoesNotAcceptTemplate, cc.GetUserName(), "private messages")
	case optRefuseChat:
		text = fmt.Appendf(nil, ErrMsgDoesNotAcceptTemplate, cc.GetUserName(), "private chats")
	}

	// The reply goes first, then what the message caused.
	res = append(res, cc.NewReply(t))
	if len(text) == 0 {
		return res // nothing to deliver
	}

	refuses := other.IsFlagSet(hotline.UserFlagRefusePM)
	if kind == optUserMessage {
		res = append(res, cc.answerFrom(other, refuses, optRefuseMessage, "private messages")...)
	}
	if refuses {
		return res
	}

	message := NewTransaction(
		hotline.TranServerMsg,
		other.ID,
		hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
		hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
		hotline.NewField(hotline.FieldOptions, binary.BigEndian.AppendUint16(nil, uint16(kind))),
		hotline.NewField(hotline.FieldData, text),
	)
	// Later versions of Hotline include the original message in the FieldQuotingMsg field so
	// the receiving client can display both the received message and what it is in reply to.
	if quote := t.Field(hotline.FieldQuotingMsg).Data; len(quote) > 0 {
		message.Fields = append(message.Fields, hotline.NewField(hotline.FieldQuotingMsg, quote))
	}
	return append(res, message)
}

// The values of 113 Options in a private message.
const (
	optUserMessage       = 1
	optRefuseMessage     = 2
	optRefuseChat        = 3
	optAutomaticResponse = 4
)

// defaultAutoReply is what the original servers answer for a user who has turned the automatic
// response on and given no text for it.
const defaultAutoReply = "I'm not able to respond right now. Please try later!"

// fieldNumber reads a number a client sent in one, two or four bytes, as the original servers
// do. An empty or missing field, or one of another size, is 0.
func fieldNumber(data []byte) uint32 {
	switch len(data) {
	case 1:
		return uint32(data[0])
	case 2:
		return uint32(binary.BigEndian.Uint16(data))
	case 4:
		return binary.BigEndian.Uint32(data)
	}
	return 0
}

// userIDFrom reads a user ID a client sent in one, two or four bytes, as the original servers do.
// It is not ok for a field of another size, or a number no user ID can be.
func userIDFrom(data []byte) (id hotline.ClientID, ok bool) {
	if n := fieldNumber(data); (len(data) == 1 || len(data) == 2 || len(data) == 4) && n <= 0xFFFF {
		return hotline.ClientID(n), true
	}
	return 0, false
}

// chatIDFrom reads a chat ID a client sent in one, two or four bytes.
func chatIDFrom(data []byte) (id hotline.ChatID, ok bool) {
	return hotline.ChatID(fieldNumber(data)), len(data) == 1 || len(data) == 2 || len(data) == 4
}

// answerFrom returns the one message that tells cc how the other user takes a private message or
// an invitation to a chat: the other's automatic response if they have one, otherwise, if they
// refuse it, that they do. As on the original servers, a user who refuses private messages
// himself is told nothing.
func (cc *ClientConn) answerFrom(other *ClientConn, refuses bool, refusal uint16, what string) []Transaction {
	if cc.IsFlagSet(hotline.UserFlagRefusePM) {
		return nil
	}
	text, kind := other.GetAutoReply(), uint16(optAutomaticResponse)
	if len(text) == 0 {
		if !refuses {
			return nil
		}
		text, kind = fmt.Appendf(nil, ErrMsgDoesNotAcceptTemplate, other.GetUserName(), what), refusal
	}
	return []Transaction{NewTransaction(
		hotline.TranServerMsg,
		cc.ID,
		hotline.NewField(hotline.FieldUserID, other.ID.Bytes()),
		hotline.NewField(hotline.FieldUserName, other.GetUserName()),
		hotline.NewField(hotline.FieldOptions, binary.BigEndian.AppendUint16(nil, kind)),
		hotline.NewField(hotline.FieldData, text),
	)}
}

// inviteToChat returns the invitation to a private chat for each user named in the request's 103
// fields, and what cc is told of those who refuse private chats or answer automatically. As on
// the original servers, a user who is gone, or is in the chat already, is passed over without an
// error.
//
// A user named more than once is invited once. Hotline Server 1.9.1 invites them once for each
// time, which serves nobody, and a request has room to name a user thousands of times: that many
// invitations at once would fill the user's send queue and end their connection.
func (cc *ClientConn) inviteToChat(t *Transaction, chatID hotline.ChatID) (res []Transaction) {
	members := cc.membersIfJoined(chatID)
	if len(members) == 0 {
		return nil
	}
	invited := make(map[hotline.ClientID]bool)
	for _, f := range t.Fields {
		if f.Type != hotline.FieldUserID {
			continue
		}
		targetID, ok := userIDFrom(f.Data)
		if !ok {
			continue
		}
		target := cc.Server.presentClient(targetID)
		if target == nil || slices.Contains(members, target) {
			continue
		}
		if invited[target.ID] {
			continue
		}
		invited[target.ID] = true
		refuses := target.IsFlagSet(hotline.UserFlagRefusePChat)
		res = append(res, cc.answerFrom(target, refuses, optRefuseChat, "private chats")...)
		if refuses {
			continue
		}
		res = append(res, NewTransaction(
			hotline.TranInviteToChat,
			target.ID,
			hotline.NewField(hotline.FieldChatID, chatID.Bytes()),
			hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
			hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
		))
	}
	return res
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
		return cc.NewErrReply(t, ErrMsgNotAllowedCreateChat)
	}

	// Create a new chat with self as initial member.
	newChatID := cc.Server.ChatMgr.New(cc)

	return append(
		cc.inviteToChat(t, newChatID),
		cc.NewReply(t,
			hotline.NewField(hotline.FieldChatID, newChatID.Bytes()),
			hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()),
			hotline.NewField(hotline.FieldUserIconID, cc.iconBytes()),
			hotline.NewField(hotline.FieldUserFlags, cc.FlagBytes()),
			hotline.NewField(hotline.FieldUserName, cc.GetUserName()),
		),
	)
}

// HandleInviteToChat invites a user to an existing chat.
//
// Fields used in the request:
//   - 103 User ID  Required - User to invite
//   - 114 Chat ID  Required
//
// There is no reply, as on the original servers.
func HandleInviteToChat(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessOpenChat) {
		return cc.NewErrReply(t, ErrMsgNotAllowedCreateChat)
	}

	chatID, ok := chatIDFrom(t.Field(hotline.FieldChatID).Data)
	if !ok {
		return nil
	}

	return cc.inviteToChat(t, chatID)
}

// HandleRejectChatInvite rejects an invitation to join a chat.
//
// Fields used in the request:
//   - 114 Chat ID  Required
//
// Reply is not expected.
func HandleRejectChatInvite(cc *ClientConn, t *Transaction) (res []Transaction) {
	chatID, ok := chatIDFrom(t.Field(hotline.FieldChatID).Data)
	if !ok {
		cc.Logger.Error("reject chat invite: invalid chat ID")
		return res
	}

	for _, c := range cc.Server.ChatMgr.Members(chatID) {
		if !c.Authorize(hotline.AccessReadChat) {
			continue // as with any line of the chat
		}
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
	chatID, ok := chatIDFrom(t.Field(hotline.FieldChatID).Data)
	if !ok {
		// The original servers say of a missing or empty ID what they say of a chat that is gone.
		return cc.NewErrReply(t, ErrMsgChatClosed)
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
				hotline.NewField(hotline.FieldUserIconID, cc.iconBytes()),
				hotline.NewField(hotline.FieldUserFlags, cc.FlagBytes()),
			),
		)
	}

	subject := cc.Server.ChatMgr.GetSubject(chatID)

	var replyFields []hotline.Field
	if subject != "" { // the original servers leave an empty subject out
		replyFields = append(replyFields, hotline.NewField(hotline.FieldChatSubject, []byte(subject)))
	}
	for _, c := range cc.Server.ChatMgr.Members(chatID) {
		b, err := hotline.User{
			ID:    c.ID,
			Icon:  c.GetIcon(),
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
	chatID, ok := chatIDFrom(t.Field(hotline.FieldChatID).Data)
	if !ok {
		cc.Logger.Error("leave chat: invalid chat ID")
		return res
	}

	members := cc.membersIfJoined(chatID)
	if len(members) == 0 {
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
	chatID, ok := chatIDFrom(t.Field(hotline.FieldChatID).Data)
	if !ok {
		cc.Logger.Error("set chat subject: invalid chat ID")
		return res
	}

	members := cc.membersIfJoined(chatID)
	if len(members) == 0 {
		return nil
	}

	subject := cutText(t.Field(hotline.FieldChatSubject).Data, maxChatSubjectLen)
	cc.Server.ChatMgr.SetSubject(chatID, string(subject))

	// Notify chat members of new subject. As on the original servers, an empty one is told by
	// leaving the field out.
	fields := []hotline.Field{hotline.NewField(hotline.FieldChatID, chatID.Bytes())}
	if len(subject) > 0 {
		fields = append(fields, hotline.NewField(hotline.FieldChatSubject, subject))
	}
	for _, c := range members {
		res = append(res, NewTransaction(hotline.TranNotifyChatSubject, c.ID, fields...))
	}

	return res
}
