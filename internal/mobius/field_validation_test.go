package mobius

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

func fieldValidationClient(t *testing.T) *ClientConn {
	t.Helper()
	srv, err := NewServer(WithLogger(NewTestLogger()))
	require.NoError(t, err)
	srv.Config.FileRoot = t.TempDir()
	srv.AccountManager = &YAMLAccountManager{accountDir: t.TempDir(), accounts: map[string]Account{}}
	cc := srv.NewClientConn(nopReadWriteCloser{}, "127.0.0.1:1")
	cc.Logger = srv.Logger
	cc.Account = &Account{Login: "admin"}
	for i := hotline.Access(0); i < 64; i++ {
		cc.Account.Access.Set(i)
	}
	srv.ClientMgr.Add(cc)
	return cc
}

func accountSubfields(t *testing.T, fields ...hotline.Field) hotline.Field {
	t.Helper()
	b := make([]byte, 2)
	binary.BigEndian.PutUint16(b, uint16(len(fields)))
	for _, f := range fields {
		data, err := f.MarshalBinary()
		require.NoError(t, err)
		b = append(b, data...)
	}
	return hotline.NewField(hotline.FieldData, b)
}

func TestSetClientUserInfoShortOptions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		data       []byte
		wantRefuse bool
	}{
		// As on Hotline Server 1.9.1: no field is no option, and a number counts at any width.
		{"absent", nil, false}, {"empty", []byte{}, false}, {"one byte", []byte{1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := fieldValidationClient(t)
			cc.SetFlag(hotline.UserFlagRefusePM, true)
			cc.SetAutoReply([]byte("away"))
			req := NewTransaction(hotline.TranSetClientUserInfo, cc.ID,
				hotline.NewField(hotline.FieldUserName, []byte("name")), hotline.NewField(hotline.FieldUserIconID, []byte{0, 1}))
			if tc.data != nil {
				req.Fields = append(req.Fields, hotline.NewField(hotline.FieldOptions, tc.data))
			}
			replies := HandleSetClientUserInfo(cc, &req)
			require.Len(t, replies, 1)
			assert.Equal(t, hotline.TranNotifyChangeUser, replies[0].Type)
			assert.Equal(t, tc.wantRefuse, cc.IsFlagSet(hotline.UserFlagRefusePM))
			assert.Empty(t, cc.GetAutoReply())
		})
	}
}

func TestUpdateUserOptionalFields(t *testing.T) {
	login := hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("newuser")))
	optional := []hotline.Field{
		hotline.NewField(hotline.FieldUserName, []byte("New User")),
		hotline.NewField(hotline.FieldUserPassword, []byte("password")),
		hotline.NewField(hotline.FieldUserAccess, make([]byte, 8)),
	}
	for _, omit := range []int{-1, 0, 1, 2} {
		t.Run(fmt.Sprintf("omit optional field %d", omit), func(t *testing.T) {
			cc := fieldValidationClient(t)
			fields := []hotline.Field{login}
			if omit >= 0 {
				for i, f := range optional {
					if i != omit {
						fields = append(fields, f)
					}
				}
			}
			req := NewTransaction(hotline.TranUpdateUser, cc.ID, accountSubfields(t, fields...))
			replies := HandleUpdateUser(cc, &req)
			require.Len(t, replies, 1)
			require.Equal(t, uint32(0), replies[0].ErrorCode)
			account := cc.Server.AccountManager.Get("newuser")
			require.NotNil(t, account)
			assert.Equal(t, hotline.AccessBitmap{}, account.Access)
			if omit == -1 || omit == 0 {
				assert.Empty(t, account.Name)
			} else {
				assert.Equal(t, "New User", account.Name)
			}
			password := "password"
			if omit == -1 || omit == 1 {
				password = ""
			}
			assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(account.Password), []byte(password)))
		})
	}
}

func TestUpdateUserPasswordSemanticsAndOmittedName(t *testing.T) {
	for _, tc := range []struct {
		name     string
		data     []byte
		password string
	}{
		{"omitted clears password", nil, ""}, {"sentinel keeps password", []byte{0}, "original"},
		{"new password", []byte("new"), "new"}, {"empty password", []byte{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := fieldValidationClient(t)
			var access hotline.AccessBitmap
			access.Set(hotline.AccessDownloadFile)
			require.NoError(t, cc.Server.AccountManager.Create(*NewAccount("existing", "A name", "original", access)))
			fields := []hotline.Field{
				hotline.NewField(hotline.FieldData, hotline.Obfuscate([]byte("existing"))),
				hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("existing"))),
			}
			if tc.data != nil {
				fields = append(fields, hotline.NewField(hotline.FieldUserPassword, tc.data))
			}
			req := NewTransaction(hotline.TranUpdateUser, cc.ID, accountSubfields(t, fields...))
			replies := HandleUpdateUser(cc, &req)
			require.Len(t, replies, 1)
			require.Equal(t, uint32(0), replies[0].ErrorCode)
			account := cc.Server.AccountManager.Get("existing")
			require.NotNil(t, account)
			// As on Hotline Server 1.9.1, a record without the name field clears the name, and one
			// without the access field clears the rights.
			assert.Empty(t, account.Name)
			assert.Equal(t, hotline.AccessBitmap{}, account.Access)
			assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(account.Password), []byte(tc.password)))
		})
	}
}

func TestUpdateUserRejectsMissingLoginAndMalformedAccess(t *testing.T) {
	login := hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("existing")))
	for _, tc := range []struct {
		name   string
		fields []hotline.Field
	}{
		{"no subfields", nil},
		{"wrong delete field", []hotline.Field{hotline.NewField(hotline.FieldUserName, []byte("name"))}},
		{"empty delete login", []hotline.Field{hotline.NewField(hotline.FieldData, nil)}},
		{"missing rename login", []hotline.Field{hotline.NewField(hotline.FieldData, []byte("old")), hotline.NewField(hotline.FieldUserName, []byte("name"))}},
		{"short access", []hotline.Field{login, hotline.NewField(hotline.FieldUserAccess, []byte{0})}},
		{"long access", []hotline.Field{login, hotline.NewField(hotline.FieldUserAccess, make([]byte, 9))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := fieldValidationClient(t)
			original := NewAccount("existing", "Original", "secret", hotline.AccessBitmap{})
			require.NoError(t, cc.Server.AccountManager.Create(*original))
			req := NewTransaction(hotline.TranUpdateUser, cc.ID, accountSubfields(t, tc.fields...))
			replies := HandleUpdateUser(cc, &req)
			require.Len(t, replies, 1)
			assert.NotEqual(t, uint32(0), replies[0].ErrorCode)
			assert.Equal(t, original, cc.Server.AccountManager.Get("existing"))
		})
	}
}

func TestUploadFolderValidatesItemCount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		data  []byte
		want  int
		valid bool
	}{
		{"empty", []byte{}, 0, false}, {"one byte", []byte{1}, 1, true},
		{"three bytes", []byte{0, 0, 1}, 0, false}, {"two bytes", []byte{0, 5}, 5, true},
		{"four bytes", []byte{0, 0, 0, 5}, 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := fieldValidationClient(t)
			req := NewTransaction(hotline.TranUploadFldr, cc.ID,
				hotline.NewField(hotline.FieldFileName, []byte("folder")), hotline.NewField(hotline.FieldTransferSize, []byte{0, 42}))
			if tc.data != nil {
				req.Fields = append(req.Fields, hotline.NewField(hotline.FieldFolderItemCount, tc.data))
			}
			replies := HandleUploadFolder(cc, &req)
			require.Len(t, replies, 1)
			transfers := cc.ClientFileTransferMgr.Get(FolderUpload)
			if !tc.valid {
				assert.NotEqual(t, uint32(0), replies[0].ErrorCode)
				assert.Empty(t, transfers)
				return
			}
			require.Equal(t, uint32(0), replies[0].ErrorCode)
			require.Len(t, transfers, 1)
			assert.Equal(t, tc.want, transfers[0].ItemCount())
			assert.Equal(t, []byte{0, 0, 0, 42}, transfers[0].TransferSize)
		})
	}
}

func TestUploadsValidateTransferSize(t *testing.T) {
	for _, folder := range []bool{false, true} {
		for _, tc := range []struct {
			name  string
			data  []byte
			valid bool
		}{
			{"absent", nil, true}, {"empty", []byte{}, false}, {"one byte", []byte{1}, false},
			{"three bytes", []byte{0, 0, 1}, false}, {"two bytes", []byte{0, 42}, true}, {"four bytes", []byte{0, 0, 0, 42}, true},
		} {
			kind, transferType, handler := hotline.TranUploadFile, FileUpload, HandleUploadFile
			if folder {
				kind, transferType, handler = hotline.TranUploadFldr, FolderUpload, HandleUploadFolder
			}
			t.Run(fmt.Sprintf("folder=%t/%s", folder, tc.name), func(t *testing.T) {
				cc := fieldValidationClient(t)
				req := NewTransaction(kind, cc.ID, hotline.NewField(hotline.FieldFileName, []byte("incoming")), hotline.NewField(hotline.FieldFolderItemCount, []byte{0, 1}))
				if tc.data != nil {
					req.Fields = append(req.Fields, hotline.NewField(hotline.FieldTransferSize, tc.data))
				}
				replies := handler(cc, &req)
				require.Len(t, replies, 1)
				transfers := cc.ClientFileTransferMgr.Get(transferType)
				if !tc.valid {
					assert.NotEqual(t, uint32(0), replies[0].ErrorCode)
					assert.Empty(t, transfers)
					return
				}
				require.Equal(t, uint32(0), replies[0].ErrorCode)
				require.Len(t, transfers, 1)
				if tc.data == nil {
					assert.Nil(t, transfers[0].TransferSize)
				} else {
					assert.Equal(t, []byte{0, 0, 0, 42}, transfers[0].TransferSize)
				}
				infoReq := NewTransaction(hotline.TranGetClientInfoText, cc.ID, hotline.NewField(hotline.FieldUserID, cc.ID.Bytes()))
				info := HandleGetClientInfoText(cc, &infoReq)
				require.Len(t, info, 1)
				assert.Equal(t, uint32(0), info[0].ErrorCode)
				assert.Contains(t, string(info[0].Field(hotline.FieldData).Data), "incoming")
			})
		}
	}
}

func TestResumeUploadKeepsOmittedSizeUnknown(t *testing.T) {
	cc := fieldValidationClient(t)
	require.NoError(t, os.WriteFile(filepath.Join(cc.FileRoot(), "incoming"+IncompleteFileSuffix), []byte("partial"), 0600))
	req := NewTransaction(hotline.TranUploadFile, cc.ID,
		hotline.NewField(hotline.FieldFileName, []byte("incoming")), hotline.NewField(hotline.FieldFileTransferOptions, []byte{0, 1}))
	replies := HandleUploadFile(cc, &req)
	require.Len(t, replies, 1)
	require.Equal(t, uint32(0), replies[0].ErrorCode)
	assert.NotEmpty(t, replies[0].Field(hotline.FieldFileResumeData).Data)
	transfers := cc.ClientFileTransferMgr.Get(FileUpload)
	require.Len(t, transfers, 1)
	assert.Nil(t, transfers[0].TransferSize)
	assert.Contains(t, transfers[0].String(), "?%")
}

// A name too long for the file system is a bad name, not one that is taken or an unknown error.
// One of more than 31 bytes that the file system takes is kept whole.
func TestNewFolderNameLength(t *testing.T) {
	cc := fieldValidationClient(t)
	newFolder := func(name string) []Transaction {
		req := NewTransaction(hotline.TranNewFolder, cc.ID, hotline.NewField(hotline.FieldFileName, []byte(name)))
		return HandleNewFolder(cc, &req)
	}

	kept := strings.Repeat("k", 64)
	res := newFolder(kept)
	require.Len(t, res, 1)
	require.Zero(t, res[0].ErrorCode)
	require.DirExists(t, filepath.Join(cc.FileRoot(), kept))

	long := strings.Repeat("n", 300)
	res = newFolder(long)
	require.Len(t, res, 1)
	require.EqualValues(t, 1, res[0].ErrorCode)
	require.Equal(t,
		macText(ErrMsgCreateFolderTemplate, long, failureReason(ErrInvalidPath)),
		string(res[0].Field(hotline.FieldError).Data))
}
