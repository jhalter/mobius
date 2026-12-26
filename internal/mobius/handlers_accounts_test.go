package mobius

import (
	"errors"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/mock"
	"golang.org/x/text/encoding/charmap"
)

func TestHandleGetUser(t *testing.T) {
	type args struct {
		cc *ClientConn
		t  Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []Transaction
	}{
		{
			name: "when account has a password",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessOpenUser)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "guest").Return(&Account{
								Login:    "guest",
								Name:     "Guest",
								Password: HashAndSalt([]byte("password")),
								Access:   hotline.AccessBitmap{},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranGetUser, 1,
					hotline.NewField(hotline.FieldUserLogin, []byte("guest")),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserName, []byte("Guest")),
						hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("guest"))),
						hotline.NewField(hotline.FieldUserPassword, []byte("x")),
						hotline.NewField(hotline.FieldUserAccess, []byte{0, 0, 0, 0, 0, 0, 0, 0}),
					},
				},
			},
		},
		{
			name: "when account has no password",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessOpenUser)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "guest").Return(&Account{
								Login:    "guest",
								Name:     "Guest",
								Password: HashAndSalt([]byte("")),
								Access:   hotline.AccessBitmap{},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranGetUser, 1,
					hotline.NewField(hotline.FieldUserLogin, []byte("guest")),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserName, []byte("Guest")),
						hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("guest"))),
						hotline.NewField(hotline.FieldUserAccess, []byte{0, 0, 0, 0, 0, 0, 0, 0}),
					},
				},
			},
		},
		{
			name: "when user does not have required permission",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						//Accounts: map[string]*Account{},
					},
				},
				t: NewTransaction(
					hotline.TranGetUser, 1,
					hotline.NewField(hotline.FieldUserLogin, []byte("nonExistentUser")),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedGetAccount)),
					},
				},
			},
		},
		{
			name: "when account does not exist",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessOpenUser)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "nonExistentUser").Return((*Account)(nil))
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranGetUser, 1,
					hotline.NewField(hotline.FieldUserLogin, []byte("nonExistentUser")),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					Type:      0,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(macText(ErrMsgAccountNotFoundTemplate, "nonExistentUser"))),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleGetUser(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleDeleteUser(t *testing.T) {
	type args struct {
		cc *ClientConn
		t  Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []Transaction
	}{
		{
			name: "when user exists",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDeleteUser)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "testuser").Return(&Account{Login: "testuser"})
							m.On("Delete", "testuser").Return(nil)
							return &m
						}(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{}) // TODO
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranDeleteUser, 1,
					hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("testuser"))),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
					Type:    0,
					Fields:  []hotline.Field(nil),
				},
			},
		},
		{
			name: "when user does not have required permission",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: hotline.AccessBitmap{},
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						//Accounts: map[string]*Account{},
					},
				},
				t: NewTransaction(
					hotline.TranDeleteUser, 1,
					hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("testuser"))),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to delete accounts.")),
					},
				},
			},
		},
		{
			name: "when user is currently connected",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDeleteUser)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Logger:      NewTestLogger(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "testuser").Return(&Account{Login: "testuser"})
							m.On("Delete", "testuser").Return(nil)
							return &m
						}(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									ID: 2,
									Account: &Account{
										Login: "testuser",
									},
									Connection: nopReadWriteCloser{},
									Server: &Server{
										ClientMgr: NewMemClientMgr(),
										Logger:    NewTestLogger(),
									},
								},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranDeleteUser, 1,
					hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("testuser"))),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
					Type:    0,
					Fields:  []hotline.Field(nil),
				},
				{
					// The last the session is sent: it is hung up on once this is written.
					ClientID: 2,
					Type:     hotline.TranServerMsg,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte(ErrMsgAccountDeleted)),
					},
					last: true,
				},
			},
		},
		{
			name: "when no matching connected clients",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDeleteUser)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Logger:      NewTestLogger(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "testuser").Return(&Account{Login: "testuser"})
							m.On("Delete", "testuser").Return(nil)
							return &m
						}(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									ID: 3,
									Account: &Account{
										Login: "otheruser",
									},
								},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranDeleteUser, 1,
					hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("testuser"))),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
					Type:    0,
					Fields:  []hotline.Field(nil),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleDeleteUser(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleNewUser(t *testing.T) {
	type args struct {
		cc *ClientConn
		t  Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []Transaction
	}{
		{
			name: "when user does not have required permission",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						//Accounts: map[string]*Account{},
					},
				},
				t: NewTransaction(
					hotline.TranNewUser, 1,
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to create new accounts.")),
					},
				},
			},
		},
		{
			name: "when user attempts to create account with greater access",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessCreateUser)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "userB").Return((*Account)(nil))
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranNewUser, 1,
					hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("userB"))),
					hotline.NewField(
						hotline.FieldUserAccess,
						func() []byte {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDisconUser)
							return bits[:]
						}(),
					),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("Cannot create account with more access than yourself.")),
					},
				},
			},
		},
		{
			name: "when account is created successfully",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							for i := hotline.Access(0); i < 64; i++ {
								bits.Set(i)
							}
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "userB").Return((*Account)(nil))
							m.On("Create", mock.Anything).Return(nil)
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranNewUser, 1,
					hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("userB"))),
					hotline.NewField(hotline.FieldUserName, []byte("User B")),
					hotline.NewField(hotline.FieldUserPassword, []byte("pass")),
					hotline.NewField(
						hotline.FieldUserAccess,
						func() []byte {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessCreateUser)
							return bits[:]
						}(),
					),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
				},
			},
		},
		{
			name: "when account already exists",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessCreateUser)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "userB").Return(&Account{Login: "userB"})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranNewUser, 1,
					hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("userB"))),
					hotline.NewField(hotline.FieldUserName, []byte("User B")),
					hotline.NewField(hotline.FieldUserPassword, []byte("pass")),
					hotline.NewField(hotline.FieldUserAccess, make([]byte, 8)),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(macText(ErrMsgAccountExistsTemplate, "userB"))),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleNewUser(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleListUsers(t *testing.T) {
	type args struct {
		cc *ClientConn
		t  Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []Transaction
	}{
		{
			name: "when user does not have required permission",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						//Accounts: map[string]*Account{},
					},
				},
				t: NewTransaction(
					hotline.TranNewUser, 1,
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedAdministerAccounts)),
					},
				},
			},
		},
		{
			name: "when user has required permission",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessOpenUser)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("List").Return([]Account{
								{
									Name:     "guest",
									Login:    "guest",
									Password: "zz",
									Access:   hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
								},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranGetClientInfoText, 1,
					hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte{
							0x00, 0x04, 0x00, 0x66, 0x00, 0x05, 0x67, 0x75, 0x65, 0x73, 0x74, 0x00, 0x69, 0x00, 0x05, 0x98,
							0x8a, 0x9a, 0x8c, 0x8b, 0x00, 0x6e, 0x00, 0x08, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
							0x00, 0x6a, 0x00, 0x01, 0x78,
						}),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleListUsers(tt.args.cc, &tt.args.t)

			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleUpdateUser(t *testing.T) {
	type args struct {
		cc *ClientConn
		t  Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []Transaction
	}{
		{
			name: "when action is create user without required permission",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "bbb").Return((*Account)(nil))
							return &m
						}(),
						Logger: NewTestLogger(),
					},
					Account: &Account{
						Access: hotline.AccessBitmap{0, 0, 0x40}, // Modify User
					},
				},
				t: NewTransaction(
					hotline.TranUpdateUser,
					0,
					hotline.NewField(hotline.FieldData, []byte{
						0x00, 0x04, // field count

						0x00, 0x69, // FieldUserLogin = 105
						0x00, 0x03,
						0x9d, 0x9d, 0x9d,

						0x00, 0x6a, // FieldUserPassword = 106
						0x00, 0x03,
						0x9c, 0x9c, 0x9c,

						0x00, 0x66, // FieldUserName = 102
						0x00, 0x03,
						0x61, 0x61, 0x61,

						0x00, 0x6e, // FieldUserAccess = 110
						0x00, 0x08,
						0x60, 0x70, 0x0c, 0x20, 0x03, 0x80, 0x00, 0x00,
					}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to create new accounts.")),
					},
				},
			},
		},
		{
			name: "when action is modify user without required permission",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Logger:      NewTestLogger(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "bbb").Return(&Account{})
							return &m
						}(),
					},
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranUpdateUser,
					0,
					hotline.NewField(hotline.FieldData, []byte{
						0x00, 0x04, // field count

						0x00, 0x69, // FieldUserLogin = 105
						0x00, 0x03,
						0x9d, 0x9d, 0x9d,

						0x00, 0x6a, // FieldUserPassword = 106
						0x00, 0x03,
						0x9c, 0x9c, 0x9c,

						0x00, 0x66, // FieldUserName = 102
						0x00, 0x03,
						0x61, 0x61, 0x61,

						0x00, 0x6e, // FieldUserAccess = 110
						0x00, 0x08,
						0x60, 0x70, 0x0c, 0x20, 0x03, 0x80, 0x00, 0x00,
					}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedModifyAccounts)),
					},
				},
			},
		},
		{
			name: "when action is delete user without required permission",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{TextDecoder: charmap.Macintosh.NewDecoder(), TextEncoder: charmap.Macintosh.NewEncoder()},
					Account: &Account{
						Access: hotline.AccessBitmap{0, 0, 0x40}, // Modify User
					},
				},
				t: NewTransaction(
					hotline.TranUpdateUser,
					0,
					hotline.NewField(hotline.FieldData, []byte{
						0x00, 0x01,
						0x00, 0x65,
						0x00, 0x03,
						0x88, 0x9e, 0x8b,
					}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to delete accounts.")),
					},
				},
			},
		},
		{
			name: "when action is delete user with permission",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Logger:      NewTestLogger(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "testuser").Return(&Account{Login: "testuser"})
							m.On("Delete", "testuser").Return(nil)
							return &m
						}(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									ID: 2,
									Account: &Account{
										Login: "testuser",
									},
									Connection: nopReadWriteCloser{},
									Server: &Server{
										ClientMgr: NewMemClientMgr(),
										Logger:    NewTestLogger(),
									},
								},
							})
							return &m
						}(),
					},
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDeleteUser)
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranUpdateUser,
					0,
					hotline.NewField(hotline.FieldData, []byte{
						0x00, 0x01, // 1 subfield (delete)
						0x00, 0x65, // FieldData = 101
						0x00, 0x08, // length
						0x8b, 0x9a, 0x8c, 0x8b, 0x8a, 0x8c, 0x9a, 0x8d, // obfuscated "testuser"
					}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
				},
				{
					// To the session of the deleted account, not to client 0, and the last it is sent.
					ClientID: 2,
					Type:     hotline.TranServerMsg,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte(ErrMsgAccountDeleted)),
					},
					last: true,
				},
			},
		},
		{
			name: "when action is delete user and Delete returns error",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Logger:      NewTestLogger(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "testuser").Return(&Account{Login: "testuser"})
							m.On("Delete", "testuser").Return(errors.New("disk error"))
							return &m
						}(),
					},
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDeleteUser)
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranUpdateUser,
					0,
					hotline.NewField(hotline.FieldData, []byte{
						0x00, 0x01,
						0x00, 0x65,
						0x00, 0x08,
						0x8b, 0x9a, 0x8c, 0x8b, 0x8a, 0x8c, 0x9a, 0x8d,
					}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgSaveAccounts)),
					},
				},
			},
		},
		{
			name: "when action is modify existing user with password",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Logger:      NewTestLogger(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "bbb").Return(&Account{
								Login: "bbb",
								Name:  "old name",
							})
							m.On("Update", mock.Anything, "bbb").Return(nil)
							return &m
						}(),
					},
					Account: &Account{
						// ModifyUser plus every bit the request grants.
						Access: hotline.AccessBitmap{0x60, 0x70, 0x4c, 0x20, 0x03, 0x80, 0x00, 0x00},
					},
				},
				t: NewTransaction(
					hotline.TranUpdateUser,
					0,
					hotline.NewField(hotline.FieldData, []byte{
						0x00, 0x05, // field count

						0x00, 0x65, // FieldData = 101, the old login
						0x00, 0x03,
						0x9d, 0x9d, 0x9d,

						0x00, 0x69, // FieldUserLogin = 105
						0x00, 0x03,
						0x9d, 0x9d, 0x9d,

						0x00, 0x6a, // FieldUserPassword = 106
						0x00, 0x03,
						0x9c, 0x9c, 0x9c,

						0x00, 0x66, // FieldUserName = 102
						0x00, 0x03,
						0x61, 0x61, 0x61,

						0x00, 0x6e, // FieldUserAccess = 110
						0x00, 0x08,
						0x60, 0x70, 0x0c, 0x20, 0x03, 0x80, 0x00, 0x00,
					}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
				},
			},
		},
		{
			name: "when action is modify existing user with password cleared",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Logger:      NewTestLogger(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "bbb").Return(&Account{
								Login: "bbb",
								Name:  "old name",
							})
							m.On("Update", mock.Anything, "bbb").Return(nil)
							return &m
						}(),
					},
					Account: &Account{
						// ModifyUser plus every bit the request grants.
						Access: hotline.AccessBitmap{0x60, 0x70, 0x4c, 0x20, 0x03, 0x80, 0x00, 0x00},
					},
				},
				t: NewTransaction(
					hotline.TranUpdateUser,
					0,
					hotline.NewField(hotline.FieldData, []byte{
						0x00, 0x04, // field count (4 subfields, no password)

						0x00, 0x65, // FieldData = 101, the old login
						0x00, 0x03,
						0x9d, 0x9d, 0x9d,

						0x00, 0x69, // FieldUserLogin = 105
						0x00, 0x03,
						0x9d, 0x9d, 0x9d,

						0x00, 0x66, // FieldUserName = 102
						0x00, 0x03,
						0x61, 0x61, 0x61,

						0x00, 0x6e, // FieldUserAccess = 110
						0x00, 0x08,
						0x60, 0x70, 0x0c, 0x20, 0x03, 0x80, 0x00, 0x00,
					}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
				},
			},
		},
		{
			name: "when action is create user with valid permissions",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Logger:      NewTestLogger(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "bbb").Return((*Account)(nil))
							m.On("Create", mock.Anything).Return(nil)
							return &m
						}(),
					},
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessCreateUser)
							// Set all bits that the new account will have
							for i := hotline.Access(0); i < 64; i++ {
								bits.Set(i)
							}
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranUpdateUser,
					0,
					hotline.NewField(hotline.FieldData, []byte{
						0x00, 0x04, // field count

						0x00, 0x69, // FieldUserLogin = 105
						0x00, 0x03,
						0x9d, 0x9d, 0x9d,

						0x00, 0x6a, // FieldUserPassword = 106
						0x00, 0x03,
						0x9c, 0x9c, 0x9c,

						0x00, 0x66, // FieldUserName = 102
						0x00, 0x03,
						0x61, 0x61, 0x61,

						0x00, 0x6e, // FieldUserAccess = 110
						0x00, 0x08,
						0x60, 0x70, 0x0c, 0x20, 0x03, 0x80, 0x00, 0x00,
					}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
				},
			},
		},
		{
			name: "when action is create user with escalated privileges",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Logger:      NewTestLogger(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "bbb").Return((*Account)(nil))
							return &m
						}(),
					},
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessCreateUser)
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranUpdateUser,
					0,
					hotline.NewField(hotline.FieldData, []byte{
						0x00, 0x04, // field count

						0x00, 0x69, // FieldUserLogin = 105
						0x00, 0x03,
						0x9d, 0x9d, 0x9d,

						0x00, 0x6a, // FieldUserPassword = 106
						0x00, 0x03,
						0x9c, 0x9c, 0x9c,

						0x00, 0x66, // FieldUserName = 102
						0x00, 0x03,
						0x61, 0x61, 0x61,

						0x00, 0x6e, // FieldUserAccess = 110
						0x00, 0x08,
						0x00, 0x00, 0x02, 0x00, 0x00, 0x00, 0x00, 0x00, // AccessDisconUser set (bit 22)
					}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("Cannot create account with more access than yourself.")),
					},
				},
			},
		},
		{
			name: "when action is create user and Create returns error",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Logger:      NewTestLogger(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "bbb").Return((*Account)(nil))
							m.On("Create", mock.Anything).Return(ErrAccountExists)
							return &m
						}(),
					},
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							// Set all bits so privilege check passes
							for i := hotline.Access(0); i < 64; i++ {
								bits.Set(i)
							}
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranUpdateUser,
					0,
					hotline.NewField(hotline.FieldData, []byte{
						0x00, 0x04, // field count

						0x00, 0x69, // FieldUserLogin = 105
						0x00, 0x03,
						0x9d, 0x9d, 0x9d,

						0x00, 0x6a, // FieldUserPassword = 106
						0x00, 0x03,
						0x9c, 0x9c, 0x9c,

						0x00, 0x66, // FieldUserName = 102
						0x00, 0x03,
						0x61, 0x61, 0x61,

						0x00, 0x6e, // FieldUserAccess = 110
						0x00, 0x08,
						0x60, 0x70, 0x0c, 0x20, 0x03, 0x80, 0x00, 0x00,
					}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(macText(ErrMsgAccountExistsTemplate, "bbb"))),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.args.cc.Server.ClientMgr == nil {
				tt.args.cc.Server.ClientMgr = NewMemClientMgr()
			}
			gotRes := HandleUpdateUser(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleSetUser(t *testing.T) {
	type args struct {
		cc *ClientConn
		t  Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []Transaction
	}{
		{
			name: "when user does not have required permission",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					Server: &Server{TextDecoder: charmap.Macintosh.NewDecoder(), TextEncoder: charmap.Macintosh.NewEncoder()},
				},
				t: NewTransaction(
					hotline.TranSetUser, 1,
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					Type:      0,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedModifyAccounts)),
					},
				},
			},
		},
		{
			name: "when account is not found",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessModifyUser)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "testuser").Return((*Account)(nil))
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSetUser, 1,
					hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("testuser"))),
					hotline.NewField(hotline.FieldUserName, []byte("Test User")),
					hotline.NewField(hotline.FieldUserAccess, make([]byte, 8)),
				),
			},
			wantRes: []Transaction{
				{
					ClientID:  1,
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(macText(ErrMsgAccountNotFoundTemplate, "testuser"))),
					},
				},
			},
		},
		{
			name: "when Update returns an error",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessModifyUser)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "testuser").Return(&Account{
								Login: "testuser",
								Name:  "Old Name",
							})
							m.On("Update", mock.Anything, "testuser").Return(errors.New("disk full"))
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSetUser, 1,
					hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("testuser"))),
					hotline.NewField(hotline.FieldUserName, []byte("New Name")),
					hotline.NewField(hotline.FieldUserAccess, make([]byte, 8)),
				),
			},
			wantRes: []Transaction{
				{
					ClientID:  1,
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(macText(ErrMsgModifyAccountTemplate, "testuser", failureReason(errors.New("disk full"))))),
					},
				},
			},
		},
		{
			name: "when update is successful with password change",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessModifyUser)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						AccountManager: func() *MockAccountManager {
							m := MockAccountManager{}
							m.On("Get", "testuser").Return(&Account{
								Login: "testuser",
								Name:  "Old Name",
							})
							m.On("Update", mock.Anything, "testuser").Return(nil)
							return &m
						}(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSetUser, 1,
					hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte("testuser"))),
					hotline.NewField(hotline.FieldUserName, []byte("New Name")),
					hotline.NewField(hotline.FieldUserPassword, []byte("newpass")),
					hotline.NewField(hotline.FieldUserAccess, make([]byte, 8)),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					IsReply:  true,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleSetUser(tt.args.cc, &tt.args.t)

			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}
