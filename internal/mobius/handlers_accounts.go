package mobius

import (
	"errors"
	"io"

	"github.com/jhalter/hotline"
)

// HandleSetUser sets the information for a specific user in the server's list of allowed users.
//
// Fields used in the request:
//   - 105 User login     Required
//   - 106 User password  Optional
//   - 102 User name      Required
//   - 110 User access    Required - User access privileges bitmap
//
// Fields used in the reply: None
func HandleSetUser(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessModifyUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedModifyAccounts)
	}

	login := t.Field(hotline.FieldUserLogin).DecodeObfuscatedString()
	userName := string(t.Field(hotline.FieldUserName).Data)

	newAccessLvl := t.Field(hotline.FieldUserAccess).Data

	account := cc.Server.AccountManager.Get(login)
	if account == nil {
		return cc.NewErrReply(t, cc.errText(ErrMsgAccountNotFoundTemplate, login))
	}
	if !holdsAll(cc, account.Access) {
		return cc.NewErrReply(t, ErrMsgAccountMorePriv)
	}
	// As on Hotline Server 1.9.1, a request without the access field leaves the account with no
	// rights: the original clients send the field with every save.
	var newAccess hotline.AccessBitmap
	if len(newAccessLvl) > 0 {
		newAccess = account.Access
		copy(newAccess[:], newAccessLvl)
	}
	if !holdsAll(cc, newAccess) {
		return cc.NewErrReply(t, ErrMsgGrantMoreAccess)
	}

	account.Name = userName
	account.Access = newAccess

	// If the password field is cleared in the Hotline edit user UI, the SetUser transaction does
	// not include FieldUserPassword
	if t.Field(hotline.FieldUserPassword).Data == nil {
		account.Password = HashAndSalt([]byte(""))
	}

	if newPass := t.Field(hotline.FieldUserPassword).Data; newPass != nil && !passwordUnchanged(newPass) {
		account.Password = HashAndSalt(newPass)
	}

	err := cc.Server.AccountManager.Update(*account, account.Login)
	if err != nil {
		cc.Logger.Error("Error updating account", "err", err)
		return cc.NewErrReply(t, cc.accountUpdateErrMsg(err, account.Login))
	}

	// The reply goes first, then the notices that follow from the change.
	return append(append(res, cc.NewReply(t)), updateAccountSessions(cc, account.Login, *account)...)
}

// updateAccountSessions applies a saved account update to every matching session. It returns the
// notices that follow from it, for sending after the reply to the request that made the change.
func updateAccountSessions(cc *ClientConn, previousLogin string, account Account) (notices []Transaction) {
	for _, c := range cc.Server.ClientMgr.List() {
		if current := c.GetAccount(); current == nil || current.Login != previousLogin {
			continue
		}

		// Each session owns its snapshot. Replacing it also tracks login renames without
		// mutating identity fields that other goroutines may still be reading.
		before := *c.GetAccount()
		updated := account
		c.SetAccount(&updated)
		c.updateAccessFlags()

		// As on the original servers, a session is told of its access only if it changed.
		if before.Access != account.Access {
			notices = append(notices, NewTransaction(hotline.TranUserAccess, c.ID, hotline.NewField(hotline.FieldUserAccess, c.AccessBytes())))
		}
		if !c.isPresent() {
			continue // Others learn of the user, and these flags, on arrival.
		}

		// Someone who may not choose a name goes by the account's. When the account is given the
		// right back, the session takes the name its client last asked for.
		oldName, newName := string(c.GetUserName()), c.GetUserName()
		switch asked := c.nameAskedFor(); {
		case !account.Access.IsSet(hotline.AccessAnyName):
			newName = nickname([]byte(account.Name))
		case !before.Access.IsSet(hotline.AccessAnyName) && len(asked) > 0 &&
			(cc.Server.BanList == nil || !cc.Server.BanList.IsNicknameBanned(string(nickname(asked)))):
			newName = nickname(asked)
		}
		if oldName != string(newName) {
			c.SetUserName(newName)
			if cc.Server.Presence != nil {
				cc.Server.Presence.UserRenamed(previousLogin, oldName, string(newName), c.IP())
			}
		}
		// And everybody is told of the user only if the access, which the flags follow from, or
		// the name changed.
		if oldName == string(newName) && before.Access == account.Access {
			continue
		}
		for _, other := range cc.Server.presentClients() {
			notices = append(notices, NewTransaction(hotline.TranNotifyChangeUser, other.ID,
				hotline.NewField(hotline.FieldUserID, c.ID.Bytes()),
				hotline.NewField(hotline.FieldUserFlags, c.FlagBytes()),
				hotline.NewField(hotline.FieldUserName, c.GetUserName()),
				hotline.NewField(hotline.FieldUserIconID, c.iconBytes()),
			))
		}
	}
	return notices
}

// hangUpOnAccount returns the notice that tells each session of a deleted account that it is
// gone. It is the last the session is sent.
func hangUpOnAccount(s *Server, login string) (notices []Transaction) {
	for _, client := range s.ClientMgr.List() {
		if client.GetAccount().Login == login {
			notice := NewTransaction(hotline.TranServerMsg, client.ID,
				hotline.NewField(hotline.FieldData, []byte(ErrMsgAccountDeleted)),
			)
			notice.last = true
			notices = append(notices, notice)
		}
	}
	return notices
}

// HandleGetUser requests the information for a specific user from the server's list of allowed users.
//
// Fields used in the request:
//   - 105 User login  Required
//
// Fields used in the reply:
//   - 102 User name      Account display name
//   - 105 User login     Account login (encoded, each character negated)
//   - 106 User password  "x" if the account has a password, omitted otherwise
//   - 110 User access    User access privileges bitmap
func HandleGetUser(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessOpenUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedGetAccount)
	}

	login := string(t.Field(hotline.FieldUserLogin).Data)
	account := cc.Server.AccountManager.Get(login)
	if account == nil {
		return cc.NewErrReply(t, cc.errText(ErrMsgAccountNotFoundTemplate, login))
	}

	// Never send the stored hash: it is crackable offline, and a client that sends the
	// field back unchanged in SetUser would have the hash itself become the password.
	var fields []hotline.Field
	if account.Name != "" { // the original servers leave an empty name out
		fields = append(fields, hotline.NewField(hotline.FieldUserName, []byte(account.Name)))
	}
	fields = append(fields, hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte(login))))
	if account.HasPassword() {
		fields = append(fields, hotline.NewField(hotline.FieldUserPassword, []byte(passwordPlaceholder)))
	}
	fields = append(fields, hotline.NewField(hotline.FieldUserAccess, account.Access[:]))

	return append(res, cc.NewReply(t, fields...))
}

// HandleListUsers returns a list of all user accounts on the server.
// This is a server-specific transaction not in the original Hotline protocol.
//
// Fields used in the request: None
//
// Fields used in the reply:
//   - 101 Data  Repeated - Serialized account data for each user
func HandleListUsers(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessOpenUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedAdministerAccounts)
	}

	var userFields []hotline.Field
	for _, acc := range cc.Server.AccountManager.List() {
		b, err := io.ReadAll(&acc)
		if err != nil {
			cc.Logger.Error("Error reading account", "account", acc.Login, "err", err)
			continue
		}

		userFields = append(userFields, hotline.NewField(hotline.FieldData, b))
	}

	return append(res, cc.NewReply(t, userFields...))
}

// HandleUpdateUser is used by the v1.5+ multi-user editor to perform account editing for multiple users at a time.
// An update can be a mix of these actions:
// * Create user
// * Delete user
// * Modify user (including renaming the account login)
//
// The Transaction sent by the client includes one data field per user that was modified.  This data field in turn
// contains another data field encoded in its payload with a varying number of sub fields depending on which action is
// performed.  This seems to be the only place in the Hotline protocol where a data field contains another data field.
// HandleUpdateUser processes batch user account operations from the v1.5+ multi-user editor.
// This handler supports creating, deleting, and modifying multiple user accounts in a single transaction.
//
// Fields used in the request:
// * 101	Data				Repeated - Each contains encoded sub-fields for one user operation
//
// Sub-fields for user operations:
// * 101	Data				Optional - Original login name (for rename operations)
// * 105	User Login			Required - Login name (new name for renames)
// * 102	User Name			Optional - Display name (for create/modify)
// * 106	User Password		Optional - Password (for create/modify)
// * 110	User Access			Optional - Access permissions (for create/modify)
//
// Fields used in the reply:
// None
func HandleUpdateUser(cc *ClientConn, t *Transaction) (res []Transaction) {
	// As in the original server, a client with some of these permissions is told which one is
	// missing for the change it asks for.
	if !cc.Authorize(hotline.AccessCreateUser) && !cc.Authorize(hotline.AccessDeleteUser) && !cc.Authorize(hotline.AccessModifyUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedModifyAccounts)
	}

	// record carries out one record of the request. It returns the text of the error to answer
	// with if the record fails.
	var deleted []string
	var notices []Transaction
	record := func(subFields []hotline.Field) string {

		// A single FieldData subfield identifies a delete operation.
		deleteLogin := findField(hotline.FieldData, subFields)
		if len(subFields) == 1 && deleteLogin != nil {
			if len(deleteLogin.Data) == 0 {
				return ErrMsgSaveAccounts
			}
			if !cc.Authorize(hotline.AccessDeleteUser) {
				return ErrMsgNotAllowedDeleteAccounts
			}

			login := deleteLogin.DecodeObfuscatedString()

			cc.Logger.Info("DeleteUser", "login", login)

			target := cc.Server.AccountManager.Get(login)
			if target == nil {
				return ErrMsgSaveAccounts
			}
			if !holdsAll(cc, target.Access) {
				return ErrMsgAccountMorePriv
			}
			login = target.Login // as the account is kept, whatever case the client wrote

			if err := cc.Server.AccountManager.Delete(login); err != nil {
				cc.Logger.Error("Error deleting account", "err", err)
				return ErrMsgSaveAccounts
			}

			deleted = append(deleted, login)

			return ""
		}

		// Validate required and fixed-width subfields before changing an account.
		loginField := findField(hotline.FieldUserLogin, subFields)
		if loginField == nil {
			return ErrMsgSaveAccounts
		}
		oldLoginField := findField(hotline.FieldData, subFields)
		if len(loginField.Data) == 0 && oldLoginField != nil {
			return ErrMsgSaveAccounts
		}
		nameField := findField(hotline.FieldUserName, subFields)
		passwordField := findField(hotline.FieldUserPassword, subFields)
		accessField := findField(hotline.FieldUserAccess, subFields)
		if accessField != nil && len(accessField.Data) != len(hotline.AccessBitmap{}) {
			return ErrMsgSaveAccounts
		}

		// login of the account to update
		var accountToUpdate, loginToRename string

		// If FieldData is included, this is a rename operation where FieldData contains the login of the existing
		// account and FieldUserLogin contains the new login.
		if findField(hotline.FieldData, subFields) != nil {
			loginToRename = string(hotline.Obfuscate(findField(hotline.FieldData, subFields).Data))
		}
		userLogin := loginField.DecodeObfuscatedString()
		if loginToRename != "" {
			accountToUpdate = loginToRename
		} else {
			accountToUpdate = userLogin
		}

		// A record without the old login is a new account, as in Hotline Server 1.9.1: the 1.9
		// client names the old login in every edit. If the login is taken, the sender is told in a
		// server message and the existing account is left alone.
		// An empty login counts as one that is taken, as on the original server.
		if oldLoginField == nil && (userLogin == "" || cc.Server.AccountManager.Get(userLogin) != nil) {
			if !cc.Authorize(hotline.AccessCreateUser) {
				return ErrMsgNotAllowedCreateAccounts
			}
			res = append(res,
				NewTransaction(hotline.TranServerMsg, cc.ID,
					hotline.NewField(hotline.FieldData, []byte(cc.errText(ErrMsgAccountExistsTemplate, userLogin))),
					hotline.NewField(hotline.FieldChatOptions, []byte{0, 1}),
				),
			)
			return ""
		}

		// A record that names an old login no account has is refused, and makes nothing.
		if oldLoginField != nil && cc.Server.AccountManager.Get(accountToUpdate) == nil {
			return ErrMsgSaveAccounts
		}

		// Check if accountToUpdate has an existing account.  If so, we know we are updating an existing user.
		if acc := cc.Server.AccountManager.Get(accountToUpdate); acc != nil {
			accountToUpdate = acc.Login // as the account is kept, whatever case the client wrote
			if loginToRename != "" {
				cc.Logger.Info("RenameUser", "prevLogin", accountToUpdate, "newLogin", userLogin)
			} else {
				cc.Logger.Info("UpdateUser", "login", accountToUpdate)
			}

			// Account exists, so this is an update action.
			if !cc.Authorize(hotline.AccessModifyUser) {
				return ErrMsgNotAllowedModifyAccounts
			}
			if !holdsAll(cc, acc.Access) {
				return ErrMsgAccountMorePriv
			}
			if accessField != nil {
				var newAccess hotline.AccessBitmap
				copy(newAccess[:], accessField.Data)
				if !holdsAll(cc, newAccess) {
					return ErrMsgGrantMoreAccess
				}
			}
			// Reject an invalid or taken login before changing anything. The account
			// manager enforces the same rules; this only gives the client a clear reply.
			if userLogin != accountToUpdate {
				if err := ValidateLogin(userLogin); err != nil {
					return ErrMsgInvalidLogin
				}
			}

			// This part is a bit tricky. There are three possibilities:
			// 1) The transaction is intended to update the password.
			//	  In this case, FieldUserPassword is sent with the new password.
			// 2) The transaction is intended to remove the password.
			//    In this case, FieldUserPassword is not sent.
			// 3) The transaction updates the users access bits, but not the password.
			//    In this case, FieldUserPassword is sent with zero as the only byte, or with the
			//    placeholder HandleGetUser returned.
			if passwordField != nil {
				newPass := passwordField.Data
				if !passwordUnchanged(newPass) {
					acc.Password = HashAndSalt(newPass)
				}
			} else {
				acc.Password = HashAndSalt([]byte(""))
			}

			// As on Hotline Server 1.9.1, a record without the access field clears the rights.
			acc.Access = hotline.AccessBitmap{}
			if accessField != nil {
				copy(acc.Access[:], accessField.Data)
			}

			// And one without the name field clears the name.
			acc.Name = ""
			if nameField != nil {
				acc.Name = string(nameField.Data)
			}

			err := cc.Server.AccountManager.Update(*acc, userLogin)

			if err != nil {
				cc.Logger.Error("update user: update account", "err", err)
				if errors.Is(err, ErrInvalidLogin) {
					return ErrMsgInvalidLogin
				}
				return ErrMsgSaveAccounts
			}
			acc.Login = userLogin
			notices = append(notices, updateAccountSessions(cc, accountToUpdate, *acc)...)
		} else {
			if !cc.Authorize(hotline.AccessCreateUser) {
				return ErrMsgNotAllowedCreateAccounts
			}

			cc.Logger.Info("CreateUser", "login", userLogin)

			if err := ValidateLogin(userLogin); err != nil {
				return cc.accountCreateErrMsg(err, userLogin)
			}

			var newAccess hotline.AccessBitmap
			if accessField != nil {
				copy(newAccess[:], accessField.Data)
			}

			// Prevent account from creating new account with greater permission
			if !holdsAll(cc, newAccess) {
				return ErrMsgAccountMoreAccess
			}

			var name, password string
			if nameField != nil {
				name = string(nameField.Data)
			}
			if passwordField != nil {
				password = string(passwordField.Data)
			}
			account := NewAccount(
				userLogin,
				name,
				password,
				newAccess,
			)

			err := cc.Server.AccountManager.Create(*account)
			if err != nil {
				cc.Logger.Error("Error creating account", "err", err)
				return cc.accountCreateErrMsg(err, userLogin)
			}
		}
		return ""
	}

	// As on the original server, a record that fails does not keep the ones after it from being
	// carried out; the request is then answered with the first error. A request without a record
	// is an error too.
	failure := ""
	if len(t.Fields) == 0 {
		failure = ErrMsgSaveAccounts
	}
	for _, field := range t.Fields {
		msg := ErrMsgSaveAccounts
		subFields, err := hotline.UnmarshalFields(field.Data)
		if err != nil {
			cc.Logger.Error("update user: parse sub-fields", "err", err)
		} else {
			msg = record(subFields)
		}
		if failure == "" {
			failure = msg
		}
	}

	// As on the original server, and unlike 353 Set User, the reply follows what the sender is
	// told of logins that were taken and the notices of the changes. Last, the sessions of
	// deleted accounts are told and hung up on.
	reply := cc.NewReply(t)
	if failure != "" {
		reply = cc.NewErrReply(t, failure)[0]
	}
	res = append(append(res, notices...), reply)
	for _, login := range deleted {
		res = append(res, hangUpOnAccount(cc.Server, login)...)
	}
	return res
}

// HandleNewUser adds a new user to the server's list of allowed users.
//
// Fields used in the request:
//   - 105 User login     Required
//   - 106 User password  Required
//   - 102 User name      Required
//   - 110 User access    Required - User access privileges bitmap
//
// Fields used in the reply: None
func HandleNewUser(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessCreateUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedCreateAccounts)
	}

	login := t.Field(hotline.FieldUserLogin).DecodeObfuscatedString()

	// If the account already exists, reply with an error.
	if account := cc.Server.AccountManager.Get(login); account != nil {
		return cc.NewErrReply(t, cc.accountCreateErrMsg(ErrAccountExists, login))
	}

	if err := ValidateLogin(login); err != nil {
		return cc.NewErrReply(t, cc.accountCreateErrMsg(err, login))
	}

	var newAccess hotline.AccessBitmap
	copy(newAccess[:], t.Field(hotline.FieldUserAccess).Data)

	// Prevent account from creating new account with greater permission
	if !holdsAll(cc, newAccess) {
		return cc.NewErrReply(t, ErrMsgAccountMoreAccess)
	}

	account := NewAccount(login, string(t.Field(hotline.FieldUserName).Data), string(t.Field(hotline.FieldUserPassword).Data), newAccess)

	err := cc.Server.AccountManager.Create(*account)
	if err != nil {
		cc.Logger.Error("Error creating account", "err", err)
		return cc.NewErrReply(t, cc.accountCreateErrMsg(err, login))
	}

	return append(res, cc.NewReply(t))
}

// HandleDeleteUser deletes the specified user from the server's list of allowed users.
//
// Fields used in the request:
//   - 105 User login  Required
//
// Fields used in the reply: None
func HandleDeleteUser(cc *ClientConn, t *Transaction) (res []Transaction) {
	if !cc.Authorize(hotline.AccessDeleteUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedDeleteAccounts)
	}

	login := t.Field(hotline.FieldUserLogin).DecodeObfuscatedString()

	target := cc.Server.AccountManager.Get(login)
	if target == nil {
		return cc.NewErrReply(t, cc.errText(ErrMsgAccountNotFoundTemplate, login))
	}
	if !holdsAll(cc, target.Access) {
		return cc.NewErrReply(t, ErrMsgAccountMorePriv)
	}
	login = target.Login // as the account is kept, whatever case the client wrote

	if err := cc.Server.AccountManager.Delete(login); err != nil {
		cc.Logger.Error("Error deleting account", "err", err)
		return cc.NewErrReply(t, cc.errText(ErrMsgDeleteAccountTemplate, login, failureReason(err)))
	}

	// The reply goes first. The account's sessions are told and hung up on at once, as on the
	// original servers.
	return append(append(res, cc.NewReply(t)), hangUpOnAccount(cc.Server, login)...)
}
