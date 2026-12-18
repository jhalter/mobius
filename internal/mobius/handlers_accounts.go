package mobius

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"time"

	"github.com/jhalter/mobius/hotline"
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
func HandleSetUser(cc *hotline.ClientConn, t *hotline.Transaction) (res []hotline.Transaction) {
	if !cc.Authorize(hotline.AccessModifyUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedModifyAccounts)
	}

	login := t.GetField(hotline.FieldUserLogin).DecodeObfuscatedString()
	userName := string(t.GetField(hotline.FieldUserName).Data)

	newAccessLvl := t.GetField(hotline.FieldUserAccess).Data

	account := cc.Server.AccountManager.Get(login)
	if account == nil {
		return cc.NewErrReply(t, ErrMsgAccountNotFound)
	}
	if !holdsAll(cc, account.Access) {
		return cc.NewErrReply(t, ErrMsgAccountMorePriv)
	}
	newAccess := account.Access
	copy(newAccess[:], newAccessLvl)
	if !holdsAll(cc, newAccess) {
		return cc.NewErrReply(t, ErrMsgGrantMoreAccess)
	}

	account.Name = userName
	account.Access = newAccess

	// If the password field is cleared in the Hotline edit user UI, the SetUser transaction does
	// not include FieldUserPassword
	if t.GetField(hotline.FieldUserPassword).Data == nil {
		account.Password = hotline.HashAndSalt([]byte(""))
	}

	if newPass := t.GetField(hotline.FieldUserPassword).Data; newPass != nil && !passwordUnchanged(newPass) {
		account.Password = hotline.HashAndSalt(newPass)
	}

	err := cc.Server.AccountManager.Update(*account, account.Login)
	if err != nil {
		cc.Logger.Error("Error updating account", "err", err)
		return cc.NewErrReply(t, accountUpdateErrMsg(err, account.Login))
	}

	updateAccountSessions(cc, login, *account)

	return append(res, cc.NewReply(t))
}

// updateAccountSessions applies a saved account update to every matching session. Send
// notifications immediately so a later failure in a batch cannot discard them.
func updateAccountSessions(cc *hotline.ClientConn, previousLogin string, account hotline.Account) {
	for _, c := range cc.Server.ClientMgr.List() {
		if current := c.GetAccount(); current == nil || current.Login != previousLogin {
			continue
		}

		// Each session owns its snapshot. Replacing it also tracks login renames without
		// mutating identity fields that other goroutines may still be reading.
		updated := account
		c.SetAccount(&updated)
		if account.Access.IsSet(hotline.AccessDisconUser) {
			c.SetFlag(hotline.UserFlagAdmin, 1)
		} else {
			c.SetFlag(hotline.UserFlagAdmin, 0)
		}

		c.Send(hotline.NewTransaction(hotline.TranUserAccess, c.ID, hotline.NewField(hotline.FieldUserAccess, c.AccessBytes())))
		cc.SendAll(
			hotline.TranNotifyChangeUser,
			hotline.NewField(hotline.FieldUserID, c.ID[:]),
			hotline.NewField(hotline.FieldUserFlags, c.FlagBytes()),
			hotline.NewField(hotline.FieldUserName, c.GetUserName()),
			hotline.NewField(hotline.FieldUserIconID, c.GetIcon()),
		)
	}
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
func HandleGetUser(cc *hotline.ClientConn, t *hotline.Transaction) (res []hotline.Transaction) {
	if !cc.Authorize(hotline.AccessOpenUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedViewAccounts)
	}

	account := cc.Server.AccountManager.Get(string(t.GetField(hotline.FieldUserLogin).Data))
	if account == nil {
		return cc.NewErrReply(t, ErrMsgAccountNotExist)
	}

	// Never send the stored hash: it is crackable offline, and a client that sends the
	// field back unchanged in SetUser would have the hash itself become the password.
	fields := []hotline.Field{
		hotline.NewField(hotline.FieldUserName, []byte(account.Name)),
		hotline.NewField(hotline.FieldUserLogin, hotline.EncodeString(t.GetField(hotline.FieldUserLogin).Data)),
	}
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
func HandleListUsers(cc *hotline.ClientConn, t *hotline.Transaction) (res []hotline.Transaction) {
	if !cc.Authorize(hotline.AccessOpenUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedViewAccounts)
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
func HandleUpdateUser(cc *hotline.ClientConn, t *hotline.Transaction) (res []hotline.Transaction) {
	for _, field := range t.Fields {
		var subFields []hotline.Field

		// The first two bytes are the sub-field count; reject a malformed block
		// that is too short to contain it rather than slicing out of range.
		if len(field.Data) < 2 {
			cc.Logger.Error("update user: malformed sub-field block", "len", len(field.Data))
			return cc.NewErrReply(t, ErrMsgUpdateAccount)
		}

		// Create a new scanner for parsing incoming bytes into transaction tokens
		scanner := bufio.NewScanner(bytes.NewReader(field.Data[2:]))
		scanner.Split(hotline.FieldScanner)

		for i := 0; i < int(binary.BigEndian.Uint16(field.Data[0:2])); i++ {
			scanner.Scan()

			var field hotline.Field
			if _, err := field.Write(scanner.Bytes()); err != nil {
				cc.Logger.Error("update user: parse sub-field", "err", err)
				return cc.NewErrReply(t, ErrMsgUpdateAccount)
			}
			subFields = append(subFields, field)
		}

		// A single FieldData subfield identifies a delete operation.
		deleteLogin := hotline.GetField(hotline.FieldData, &subFields)
		if len(subFields) == 1 && deleteLogin != nil {
			if len(deleteLogin.Data) == 0 {
				return cc.NewErrReply(t, ErrMsgUpdateAccount)
			}
			if !cc.Authorize(hotline.AccessDeleteUser) {
				return cc.NewErrReply(t, ErrMsgNotAllowedDeleteAccounts)
			}

			login := deleteLogin.DecodeObfuscatedString()

			cc.Logger.Info("DeleteUser", "login", login)

			target := cc.Server.AccountManager.Get(login)
			if target == nil {
				return cc.NewErrReply(t, ErrMsgAccountNotFound)
			}
			if !holdsAll(cc, target.Access) {
				return cc.NewErrReply(t, ErrMsgAccountMorePriv)
			}

			if err := cc.Server.AccountManager.Delete(login); err != nil {
				cc.Logger.Error("Error deleting account", "err", err)
				return cc.NewErrReply(t, ErrMsgDeleteAccount)
			}

			for _, client := range cc.Server.ClientMgr.List() {
				if client.GetAccount().Login == login {
					//					"You are logged in with an account which was deleted."

					res = append(res,
						hotline.NewTransaction(hotline.TranServerMsg, [2]byte{},
							hotline.NewField(hotline.FieldData, []byte(ErrMsgAccountDeleted)),
							hotline.NewField(hotline.FieldChatOptions, []byte{0}),
						),
					)

					go func(c *hotline.ClientConn) {
						time.Sleep(3 * time.Second)
						c.Disconnect()
					}(client)
				}
			}

			continue
		}

		// Validate required and fixed-width subfields before changing an account.
		loginField := hotline.GetField(hotline.FieldUserLogin, &subFields)
		if loginField == nil || len(loginField.Data) == 0 {
			return cc.NewErrReply(t, ErrMsgUpdateAccount)
		}
		nameField := hotline.GetField(hotline.FieldUserName, &subFields)
		passwordField := hotline.GetField(hotline.FieldUserPassword, &subFields)
		accessField := hotline.GetField(hotline.FieldUserAccess, &subFields)
		if accessField != nil && len(accessField.Data) != len(hotline.AccessBitmap{}) {
			return cc.NewErrReply(t, ErrMsgUpdateAccount)
		}

		// login of the account to update
		var accountToUpdate, loginToRename string

		// If FieldData is included, this is a rename operation where FieldData contains the login of the existing
		// account and FieldUserLogin contains the new login.
		if hotline.GetField(hotline.FieldData, &subFields) != nil {
			loginToRename = string(hotline.EncodeString(hotline.GetField(hotline.FieldData, &subFields).Data))
		}
		userLogin := loginField.DecodeObfuscatedString()
		if loginToRename != "" {
			accountToUpdate = loginToRename
		} else {
			accountToUpdate = userLogin
		}

		// Check if accountToUpdate has an existing account.  If so, we know we are updating an existing user.
		if acc := cc.Server.AccountManager.Get(accountToUpdate); acc != nil {
			if loginToRename != "" {
				cc.Logger.Info("RenameUser", "prevLogin", accountToUpdate, "newLogin", userLogin)
			} else {
				cc.Logger.Info("UpdateUser", "login", accountToUpdate)
			}

			// Account exists, so this is an update action.
			if !cc.Authorize(hotline.AccessModifyUser) {
				return cc.NewErrReply(t, ErrMsgNotAllowedModifyAccounts)
			}
			if !holdsAll(cc, acc.Access) {
				return cc.NewErrReply(t, ErrMsgAccountMorePriv)
			}
			if accessField != nil {
				var newAccess hotline.AccessBitmap
				copy(newAccess[:], accessField.Data)
				if !holdsAll(cc, newAccess) {
					return cc.NewErrReply(t, ErrMsgGrantMoreAccess)
				}
			}
			// Reject an invalid or taken login before changing anything. The account
			// manager enforces the same rules; this only gives the client a clear reply.
			if userLogin != accountToUpdate {
				if err := ValidateLogin(userLogin); err != nil {
					return cc.NewErrReply(t, ErrMsgInvalidLogin)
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
					acc.Password = hotline.HashAndSalt(newPass)
				}
			} else {
				acc.Password = hotline.HashAndSalt([]byte(""))
			}

			if accessField != nil {
				copy(acc.Access[:], accessField.Data)
			}

			if nameField != nil {
				acc.Name = string(nameField.Data)
			}

			err := cc.Server.AccountManager.Update(*acc, userLogin)

			if err != nil {
				cc.Logger.Error("update user: update account", "err", err)
				return cc.NewErrReply(t, accountUpdateErrMsg(err, userLogin))
			}
			acc.Login = userLogin
			updateAccountSessions(cc, accountToUpdate, *acc)
		} else {
			if !cc.Authorize(hotline.AccessCreateUser) {
				return cc.NewErrReply(t, ErrMsgNotAllowedCreateAccounts)
			}

			cc.Logger.Info("CreateUser", "login", userLogin)

			if err := ValidateLogin(userLogin); err != nil {
				return cc.NewErrReply(t, ErrMsgInvalidLogin)
			}

			var newAccess hotline.AccessBitmap
			if accessField != nil {
				copy(newAccess[:], accessField.Data)
			}

			// Prevent account from creating new account with greater permission
			if !holdsAll(cc, newAccess) {
				return cc.NewErrReply(t, ErrMsgAccountMoreAccess)
			}

			var name, password string
			if nameField != nil {
				name = string(nameField.Data)
			}
			if passwordField != nil {
				password = string(passwordField.Data)
			}
			account := hotline.NewAccount(
				userLogin,
				name,
				password,
				newAccess,
			)

			err := cc.Server.AccountManager.Create(*account)
			if err != nil {
				return cc.NewErrReply(t, ErrMsgAccountExists)
			}
		}
	}

	return append(res, cc.NewReply(t))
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
func HandleNewUser(cc *hotline.ClientConn, t *hotline.Transaction) (res []hotline.Transaction) {
	if !cc.Authorize(hotline.AccessCreateUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedCreateAccounts)
	}

	login := t.GetField(hotline.FieldUserLogin).DecodeObfuscatedString()

	// If the account already exists, reply with an error.
	if account := cc.Server.AccountManager.Get(login); account != nil {
		return cc.NewErrReply(t, fmt.Sprintf(ErrMsgAccountExistsTemplate, login))
	}

	if err := ValidateLogin(login); err != nil {
		return cc.NewErrReply(t, ErrMsgInvalidLogin)
	}

	var newAccess hotline.AccessBitmap
	copy(newAccess[:], t.GetField(hotline.FieldUserAccess).Data)

	// Prevent account from creating new account with greater permission
	if !holdsAll(cc, newAccess) {
		return cc.NewErrReply(t, ErrMsgAccountMoreAccess)
	}

	account := hotline.NewAccount(login, string(t.GetField(hotline.FieldUserName).Data), string(t.GetField(hotline.FieldUserPassword).Data), newAccess)

	err := cc.Server.AccountManager.Create(*account)
	if err != nil {
		return cc.NewErrReply(t, ErrMsgAccountExists)
	}

	return append(res, cc.NewReply(t))
}

// HandleDeleteUser deletes the specified user from the server's list of allowed users.
//
// Fields used in the request:
//   - 105 User login  Required
//
// Fields used in the reply: None
func HandleDeleteUser(cc *hotline.ClientConn, t *hotline.Transaction) (res []hotline.Transaction) {
	if !cc.Authorize(hotline.AccessDeleteUser) {
		return cc.NewErrReply(t, ErrMsgNotAllowedDeleteAccounts)
	}

	login := t.GetField(hotline.FieldUserLogin).DecodeObfuscatedString()

	target := cc.Server.AccountManager.Get(login)
	if target == nil {
		return cc.NewErrReply(t, ErrMsgAccountNotFound)
	}
	if !holdsAll(cc, target.Access) {
		return cc.NewErrReply(t, ErrMsgAccountMorePriv)
	}

	if err := cc.Server.AccountManager.Delete(login); err != nil {
		cc.Logger.Error("Error deleting account", "err", err)
		return cc.NewErrReply(t, ErrMsgDeleteAccount)
	}

	for _, client := range cc.Server.ClientMgr.List() {
		if client.GetAccount().Login == login {
			res = append(res,
				hotline.NewTransaction(hotline.TranServerMsg, client.ID,
					hotline.NewField(hotline.FieldData, []byte(ErrMsgAccountDeleted)),
					hotline.NewField(hotline.FieldChatOptions, []byte{2}),
				),
			)

			go func(c *hotline.ClientConn) {
				time.Sleep(2 * time.Second)
				c.Disconnect()
			}(client)
		}
	}

	return append(res, cc.NewReply(t))
}
