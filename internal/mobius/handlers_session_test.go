package mobius

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"golang.org/x/text/encoding/charmap"
)

func TestHandleGetUserNameList(t *testing.T) {
	type args struct {
		cc *ClientConn
		t  Transaction
	}
	tests := []struct {
		name string
		args args
		want []Transaction
	}{
		{
			name: "replies with userlist transaction",
			args: args{
				cc: &ClientConn{
					ID: 1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									ID:       1,
									Icon:     2,
									Flags:    3,
									UserName: []byte{0, 4},
								},
								{
									ID:       2,
									Icon:     2,
									Flags:    3,
									UserName: []byte{0, 4},
								},
							},
							)
							return &m
						}(),
					},
				},
				t: Transaction{},
			},
			want: []Transaction{
				{
					ClientID: 1,
					IsReply:  true,
					Fields: []hotline.Field{
						hotline.NewField(
							hotline.FieldUsernameWithInfo,
							[]byte{00, 01, 00, 02, 00, 03, 00, 02, 00, 04},
						),
						hotline.NewField(
							hotline.FieldUsernameWithInfo,
							[]byte{00, 02, 00, 02, 00, 03, 00, 02, 00, 04},
						),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HandleGetUserNameList(tt.args.cc, &tt.args.t)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestHandleDisconnectUser(t *testing.T) {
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
			name: "without required permission",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranDelNewsArt,
					0,
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to disconnect users.")),
					},
				},
			},
		},
		{
			name: "when target user has 'cannot be disconnected' priv",
			args: args{
				cc: &ClientConn{
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(1)).Return(&ClientConn{
								UserName: []byte("unnamed"),
								Account: &Account{
									Login: "login",
									Access: func() hotline.AccessBitmap {
										var bits hotline.AccessBitmap
										bits.Set(hotline.AccessCannotBeDiscon)
										return bits
									}(),
								},
							},
							)
							return &m
						}(),
					},
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDisconUser)
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranDelNewsArt,
					0,
					hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(macText(ErrMsgUserProtectedTemplate, "unnamed"))),
					},
				},
			},
		},
		{
			name: "with temporary ban option",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(1)).Return(&ClientConn{
								ID:         hotline.ClientID(1),
								UserName:   []byte("baduser"),
								RemoteAddr: "10.0.0.1:12345",
								Connection: nopReadWriteCloser{},
								Account: &Account{
									Login: "baduser",
									Access: func() hotline.AccessBitmap {
										var bits hotline.AccessBitmap
										return bits
									}(),
								},
								Server: &Server{
									ClientMgr: NewMemClientMgr(),
									Logger:    NewTestLogger(),
								},
							})
							return &m
						}(),
						BanList: func() *MockBanMgr {
							m := MockBanMgr{}
							m.On("Add", "10.0.0.1", mock.AnythingOfType("*time.Time")).Return(nil)
							return &m
						}(),
					},
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDisconUser)
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranDisconnectUser,
					0,
					hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
					hotline.NewField(hotline.FieldOptions, []byte{0, 1}),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					Type:     hotline.TranServerMsg,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte(ErrMsgTemporaryBan)),
					},
				},
				{
					IsReply: true,
				},
			},
		},
		{
			name: "with permanent ban option",
			args: args{
				cc: &ClientConn{
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(1)).Return(&ClientConn{
								ID:         hotline.ClientID(1),
								UserName:   []byte("baduser"),
								RemoteAddr: "10.0.0.2:12345",
								Connection: nopReadWriteCloser{},
								Account: &Account{
									Login: "baduser",
									Access: func() hotline.AccessBitmap {
										var bits hotline.AccessBitmap
										return bits
									}(),
								},
								Server: &Server{
									ClientMgr: NewMemClientMgr(),
									Logger:    NewTestLogger(),
								},
							})
							return &m
						}(),
						BanList: func() *MockBanMgr {
							m := MockBanMgr{}
							m.On("Add", "10.0.0.2", (*time.Time)(nil)).Return(nil)
							return &m
						}(),
					},
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDisconUser)
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranDisconnectUser,
					0,
					hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
					hotline.NewField(hotline.FieldOptions, []byte{0, 2}),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					Type:     hotline.TranServerMsg,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte(ErrMsgPermanentBan)),
					},
				},
				{
					IsReply: true,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleDisconnectUser(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleGetClientInfoText(t *testing.T) {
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
					hotline.TranGetClientInfoText, 1,
					hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedGetClientInfo)),
					},
				},
			},
		},
		{
			name: "with a valid user",
			args: args{
				cc: &ClientConn{
					UserName:   []byte("Testy McTest"),
					RemoteAddr: "1.2.3.4:12345",
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessGetClientInfo)
							return bits
						}(),
						Name:  "test",
						Login: "test",
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(1)).Return(&ClientConn{
								UserName:   []byte("Testy McTest"),
								RemoteAddr: "1.2.3.4:12345",
								Account: &Account{
									Access: func() hotline.AccessBitmap {
										var bits hotline.AccessBitmap
										bits.Set(hotline.AccessGetClientInfo)
										return bits
									}(),
									Name:  "test",
									Login: "test",
								},
							},
							)
							return &m
						}(),
					},
					ClientFileTransferMgr: ClientFileTransferMgr{},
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
						hotline.NewField(hotline.FieldData, []byte(
							strings.ReplaceAll(`Nickname:   Testy McTest
Name:       test
Account:    test
Address:    1.2.3.4

-------- File Downloads ---------

None.

------- Folder Downloads --------

None.

--------- File Uploads ----------

None.

-------- Folder Uploads ---------

None.

------- Waiting Downloads -------

None.
`, "\n", "\r")),
						),
						hotline.NewField(hotline.FieldUserName, []byte("Testy McTest")),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleGetClientInfoText(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

// agreedTestAccess is the access of the accounts in TestHandleTranAgreed, as it is sent to them.
var agreedTestAccess = func() []byte {
	var bits hotline.AccessBitmap
	bits.Set(hotline.AccessDisconUser)
	bits.Set(hotline.AccessAnyName)
	return bits[:]
}()

func TestHandleTranAgreed(t *testing.T) {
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
			name: "normal request flow",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDisconUser)
							bits.Set(hotline.AccessAnyName)
							return bits
						}()},
					Icon:        1,
					Flags:       1,
					Version:     190,
					SentVersion: true,
					ID:          1,
					Logger:      NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Config: Config{
							BannerFile: "Banner.jpg",
						},
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								//{
								//	ID:       [2]byte{0, 2},
								//	UserName: []byte("UserB"),
								//},
							},
							)
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranAgreed, 0,
					hotline.NewField(hotline.FieldUserName, []byte("username")),
					hotline.NewField(hotline.FieldUserIconID, []byte{0, 1}),
					hotline.NewField(hotline.FieldOptions, []byte{0, 0}),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					IsReply:  true,
					Fields:   []hotline.Field{},
				},
				{
					ClientID: 1,
					Type:     hotline.TranUserAccess,
					Fields:   []hotline.Field{hotline.NewField(hotline.FieldUserAccess, agreedTestAccess)},
				},
				{
					ClientID: 1,
					Type:     122,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldBannerType, []byte("JPEG")),
					},
				},
			},
		},
		{
			name: "without options field",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDisconUser)
							bits.Set(hotline.AccessAnyName)
							return bits
						}()},
					Icon:        1,
					Flags:       1,
					Version:     190,
					SentVersion: true,
					ID:          1,
					Logger:      NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Config: Config{
							BannerFile: "Banner.jpg",
						},
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								//{
								//	ID:       [2]byte{0, 2},
								//	UserName: []byte("UserB"),
								//},
							},
							)
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranAgreed, 0,
					hotline.NewField(hotline.FieldUserName, []byte("username")),
					hotline.NewField(hotline.FieldUserIconID, []byte{0, 1}),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					IsReply:  true,
					Fields:   []hotline.Field{},
				},
				{
					ClientID: 1,
					Type:     hotline.TranUserAccess,
					Fields:   []hotline.Field{hotline.NewField(hotline.FieldUserAccess, agreedTestAccess)},
				},
				{
					ClientID: 1,
					Type:     122,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldBannerType, []byte("JPEG")),
					},
				},
			},
		},
		{
			name: "with gif banner",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessDisconUser)
							bits.Set(hotline.AccessAnyName)
							return bits
						}()},
					Icon:        1,
					Flags:       1,
					Version:     190,
					SentVersion: true,
					ID:          1,
					Logger:      NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Config: Config{
							BannerFile: "Banner.gif",
						},
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranAgreed, 0,
					hotline.NewField(hotline.FieldUserName, []byte("username")),
					hotline.NewField(hotline.FieldUserIconID, []byte{0, 1}),
					hotline.NewField(hotline.FieldOptions, []byte{0, 0}),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					IsReply:  true,
					Fields:   []hotline.Field{},
				},
				{
					ClientID: 1,
					Type:     hotline.TranUserAccess,
					Fields:   []hotline.Field{hotline.NewField(hotline.FieldUserAccess, agreedTestAccess)},
				},
				{
					ClientID: 1,
					Type:     122,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldBannerType, []byte("GIFf")),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.args.cc.Server.SetBanner([]byte("banner"))
			gotRes := HandleTranAgreed(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleSetClientUserInfo(t *testing.T) {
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
			name: "when client does not have AccessAnyName",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					ID:       1,
					UserName: []byte("Guest"),
					Flags:    1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									ID: 1,
								},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSetClientUserInfo, 0,
					hotline.NewField(hotline.FieldUserIconID, []byte{0, 1}),
					hotline.NewField(hotline.FieldUserName, []byte("NOPE")),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					Type:     301,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserName, []byte("Guest"))},
				},
			},
		},
		{
			name: "when client has AccessAnyName and changes username",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessAnyName)
							return bits
						}(),
					},
					ID:       1,
					UserName: []byte("Guest"),
					Flags:    1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									ID: 1,
								},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSetClientUserInfo, 0,
					hotline.NewField(hotline.FieldUserName, []byte("NewName")),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					Type:     301,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 0}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserName, []byte("NewName"))},
				},
			},
		},
		{
			name: "when client updates icon with 4-byte data",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					ID:       1,
					UserName: []byte("Guest"),
					Flags:    1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									ID: 1,
								},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSetClientUserInfo, 0,
					hotline.NewField(hotline.FieldUserIconID, []byte{0, 1, 0, 5}),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					Type:     301,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 5}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserName, []byte("Guest"))},
				},
			},
		},
		{
			name: "when client updates icon with 2-byte data",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					ID:       1,
					UserName: []byte("Guest"),
					Flags:    1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									ID: 1,
								},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSetClientUserInfo, 0,
					hotline.NewField(hotline.FieldUserIconID, []byte{0, 3}),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					Type:     301,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 3}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserName, []byte("Guest"))},
				},
			},
		},
		{
			name: "when client sets user options with auto-reply",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					ID:          1,
					UserName:    []byte("Guest"),
					Flags:       1,
					Version:     0x0103,
					SentVersion: true,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									ID: 1,
								},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSetClientUserInfo, 0,
					hotline.NewField(hotline.FieldOptions, []byte{0, 4}),
					hotline.NewField(hotline.FieldAutomaticResponse, []byte("Away message")),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					Type:     301,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 0}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserName, []byte("Guest"))},
				},
			},
		},
		{
			name: "when client sets refuse private messages flag",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					ID:          1,
					UserName:    []byte("Guest"),
					Flags:       1,
					Version:     0x0103,
					SentVersion: true,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									ID: 1,
								},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSetClientUserInfo, 0,
					hotline.NewField(hotline.FieldOptions, []byte{0, 2}),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					Type:     301,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 0}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 9}),
						hotline.NewField(hotline.FieldUserName, []byte("Guest"))},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleSetClientUserInfo(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleKeepAlive(t *testing.T) {
	cc := &ClientConn{
		ID: 1,
	}
	tran := &Transaction{
		ID: 1,
	}

	got := HandleKeepAlive(cc, tran)

	assert.Len(t, got, 1)
	assert.Equal(t, true, got[0].IsReply)
	assert.Equal(t, tran.ID, got[0].ID)
}

func TestHandleUserBroadcast(t *testing.T) {
	type args struct {
		cc *ClientConn
		t  Transaction
	}
	tests := []struct {
		name string
		args args
		want []Transaction
	}{
		{
			name: "without broadcast access returns error",
			args: args{
				cc: &ClientConn{
					Account: &Account{Access: hotline.AccessBitmap{}},
					ID:      1,
				},
				t: NewTransaction(
					hotline.TranUserBroadcast, 1,
					hotline.NewField(hotline.FieldData, []byte("hello")),
				),
			},
			want: []Transaction{
				{
					ClientID:  1,
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedBroadcast)),
					},
				},
			},
		},
		{
			name: "with broadcast access sends broadcast and returns success",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessBroadcast)
							return bits
						}(),
					},
					ID: 1,
					Server: &Server{
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranUserBroadcast, 1,
					hotline.NewField(hotline.FieldData, []byte("hello everyone")),
				),
			},
			want: []Transaction{
				{
					ClientID: 1,
					IsReply:  true,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HandleUserBroadcast(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.want, got)
		})
	}
}

// presenceCall records a single PresenceTracker invocation for assertions.
type presenceCall struct {
	method      string
	login       string
	oldNickname string
	newNickname string
	nickname    string
	ip          string
}

type fakePresenceTracker struct {
	calls []presenceCall
}

func (f *fakePresenceTracker) UserConnected(login, ip string) {
	f.calls = append(f.calls, presenceCall{method: "UserConnected", login: login, ip: ip})
}

func (f *fakePresenceTracker) UserRenamed(login, oldNickname, newNickname, ip string) {
	f.calls = append(f.calls, presenceCall{method: "UserRenamed", login: login, oldNickname: oldNickname, newNickname: newNickname, ip: ip})
}

func (f *fakePresenceTracker) UserDisconnected(login, nickname, ip string) {
	f.calls = append(f.calls, presenceCall{method: "UserDisconnected", login: login, nickname: nickname, ip: ip})
}

func newPresenceTestServer(presence PresenceTracker) *Server {
	m := MockClientMgr{}
	m.On("List").Return([]*ClientConn{})
	return &Server{
		TextDecoder: charmap.Macintosh.NewDecoder(),
		TextEncoder: charmap.Macintosh.NewEncoder(),
		Config:      Config{BannerFile: "Banner.jpg"},
		ClientMgr:   &m,
		Presence:    presence,
	}
}

func TestHandleTranAgreed_AccountChangedDuringBanCheck(t *testing.T) {
	srv := newLoginTestServer(nil)
	presence := &stubPresence{}
	srv.Presence = presence
	cc := srv.NewClientConn(nopReadWriteCloser{}, "192.0.2.1:1234")
	cc.Logger = srv.Logger
	cc.Account = &Account{Login: "guest", Name: "Guest"}
	cc.Account.Access.Set(hotline.AccessAnyName)
	cc.awaitingAgreement = true
	srv.ClientMgr.Add(cc)

	// Revoke the right to choose a name while the first lookup is in progress.
	bans := &MockBanMgr{}
	srv.BanList = bans
	bans.On("IsNicknameBanned", "***").Run(func(mock.Arguments) {
		updateAccountSessions(cc, "guest", Account{Login: "guest", Name: "Guest"})
	}).Return(false).Once()
	bans.On("IsNicknameBanned", "Guest").Return(false).Once()

	req := NewTransaction(hotline.TranAgreed, 0)
	HandleTranAgreed(cc, &req)
	bans.AssertExpectations(t)
	assert.True(t, cc.isPresent())
	assert.Equal(t, "Guest", string(cc.GetUserName()))
	assert.Equal(t, []string{"guest:Guest"}, presence.renamed)
}

func TestHandleTranAgreed_NotifiesPresenceTracker(t *testing.T) {
	presence := &fakePresenceTracker{}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil)).With("remote_addr", "192.168.1.1:12345")
	cc := &ClientConn{
		Account: &Account{
			Login: "alice",
			Access: func() hotline.AccessBitmap {
				var bits hotline.AccessBitmap
				bits.Set(hotline.AccessAnyName)
				return bits
			}(),
		},
		ID:          1,
		Version:     1,
		SentVersion: true,
		RemoteAddr:  "192.168.1.1:12345",
		Logger:      logger,
		Server:      newPresenceTestServer(presence),
	}

	tr := NewTransaction(
		hotline.TranAgreed, 0,
		hotline.NewField(hotline.FieldUserName, []byte("Alice")),
		hotline.NewField(hotline.FieldUserIconID, []byte{0, 1}),
		hotline.NewField(hotline.FieldOptions, []byte{0, 0}),
	)

	HandleTranAgreed(cc, &tr)
	assert.Same(t, logger, cc.Logger, "the shared connection logger must remain immutable")
	assert.Contains(t, logs.String(), `msg="Agreement accepted" remote_addr=192.168.1.1:12345 name=Alice`)
	assert.NotContains(t, logs.String(), "Login successful")

	assert.Equal(t, []presenceCall{
		{method: "UserRenamed", login: "alice", oldNickname: "", newNickname: "Alice", ip: "192.168.1.1"},
	}, presence.calls)
}

func TestHandleSetClientUserInfo_NotifiesPresenceTracker(t *testing.T) {
	presence := &fakePresenceTracker{}
	cc := &ClientConn{
		Account: &Account{
			Login: "alice",
			Access: func() hotline.AccessBitmap {
				var bits hotline.AccessBitmap
				bits.Set(hotline.AccessAnyName)
				return bits
			}(),
		},
		ID:         1,
		UserName:   []byte("Alice"),
		RemoteAddr: "192.168.1.1:12345",
		Logger:     NewTestLogger(),
		Server:     newPresenceTestServer(presence),
	}

	tr := NewTransaction(
		hotline.TranSetClientUserInfo, 0,
		hotline.NewField(hotline.FieldUserName, []byte("Alice2")),
	)

	HandleSetClientUserInfo(cc, &tr)

	assert.Equal(t, []presenceCall{
		{method: "UserRenamed", login: "alice", oldNickname: "Alice", newNickname: "Alice2", ip: "192.168.1.1"},
	}, presence.calls)
}
