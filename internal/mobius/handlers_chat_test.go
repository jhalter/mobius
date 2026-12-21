package mobius

import (
	"encoding/binary"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/charmap"
)

func TestHandleSetChatSubject(t *testing.T) {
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
			name: "sends chat subject to private chat members",
			args: args{
				cc: &ClientConn{
					UserName: []byte{0x00, 0x01},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ChatMgr: func() *MockChatManager {
							m := MockChatManager{}
							m.On("Members", hotline.ChatID(1)).Return([]*ClientConn{
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 1,
								},
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 2,
								},
							})
							m.On("SetSubject", hotline.ChatID(1), "Test Subject")
							return &m
						}(),
						//PrivateChats: map[[4]byte]*PrivateChat{
						//	[4]byte{0, 0, 0, 1}: {
						//		Subject: "unset",
						//		ClientConn: map[[2]byte]*ClientConn{
						//			[2]byte{0, 1}: {
						//				Account: &hotline.Account{
						//					Access: AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
						//				},
						//				ID: [2]byte{0, 1},
						//			},
						//			[2]byte{0, 2}: {
						//				Account: &hotline.Account{
						//					Access: AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
						//				},
						//				ID: [2]byte{0, 2},
						//			},
						//		},
						//	},
						//},
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 1,
								},
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 2,
								},
							},
							)
							return &m
						}(),
					},
				},
				t: Transaction{
					Type: 106,
					ID:   1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 1}),
						hotline.NewField(hotline.FieldChatSubject, []byte("Test Subject")),
					},
				},
			},
			want: []Transaction{
				{
					ClientID: 1,
					Type:     119,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 1}),
						hotline.NewField(hotline.FieldChatSubject, []byte("Test Subject")),
					},
				},
				{
					ClientID: 2,
					Type:     119,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 1}),
						hotline.NewField(hotline.FieldChatSubject, []byte("Test Subject")),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HandleSetChatSubject(tt.args.cc, &tt.args.t)
			if !TranAssertEqual(t, tt.want, got) {
				t.Errorf("HandleSetChatSubject() got = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHandleLeaveChat(t *testing.T) {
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
			name: "when client 2 leaves chat",
			args: args{
				cc: &ClientConn{
					ID: 2,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ChatMgr: func() *MockChatManager {
							m := MockChatManager{}
							m.On("Members", hotline.ChatID(1)).Return([]*ClientConn{
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 1,
								},
							})
							m.On("Leave", hotline.ChatID(1), hotline.ClientID(2))
							m.On("GetSubject").Return("unset")
							return &m
						}(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get").Return([]*ClientConn{
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 1,
								},
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 2,
								},
							},
							)
							return &m
						}(),
					},
				},
				t: NewTransaction(hotline.TranDeleteUser, 0, hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 1})),
			},
			want: []Transaction{
				{
					ClientID: 1,
					Type:     118,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 1}),
						hotline.NewField(hotline.FieldUserID, []byte{0, 2}),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HandleLeaveChat(tt.args.cc, &tt.args.t)
			if !TranAssertEqual(t, tt.want, got) {
				t.Errorf("HandleLeaveChat() got = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHandleChatSend(t *testing.T) {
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
			name: "sends chat msg transaction to all clients",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessSendChat)
							return bits
						}(),
					},
					UserName: []byte{0x00, 0x01},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 1,
								},
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 2,
								},
							},
							)
							return &m
						}(),
					},
				},
				t: Transaction{
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("hai")),
					},
				},
			},
			want: []Transaction{
				{
					ClientID: 1,
					IsReply:  false,
					Type:     106,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte{0x0d, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x00, 0x01, 0x3a, 0x20, 0x20, 0x68, 0x61, 0x69}),
					},
				},
				{
					ClientID: 2,
					IsReply:  false,
					Type:     106,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte{0x0d, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x00, 0x01, 0x3a, 0x20, 0x20, 0x68, 0x61, 0x69}),
					},
				},
			},
		},
		{
			name: "treats Chat Type 00 00 00 00 as a public chat message",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessSendChat)
							return bits
						}(),
					},
					UserName: []byte{0x00, 0x01},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 1,
								},
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 2,
								},
							},
							)
							return &m
						}(),
					},
				},
				t: Transaction{
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("hai")),
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 0}),
					},
				},
			},
			want: []Transaction{
				{
					ClientID: 1,
					Type:     106,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte{0x0d, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x00, 0x01, 0x3a, 0x20, 0x20, 0x68, 0x61, 0x69}),
					},
				},
				{
					ClientID: 2,
					Type:     106,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte{0x0d, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x00, 0x01, 0x3a, 0x20, 0x20, 0x68, 0x61, 0x69}),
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
					hotline.TranChatSend, 1,
					hotline.NewField(hotline.FieldData, []byte("hai")),
				),
			},
			want: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to participate in chat.")),
					},
				},
			},
		},
		{
			name: "sends chat msg as emote if FieldChatOptions is set to 1",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessSendChat)
							return bits
						}(),
					},
					UserName: []byte("Testy McTest"),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 1,
								},
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 2,
								},
							},
							)
							return &m
						}(),
					},
				},
				t: Transaction{
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("performed action")),
						hotline.NewField(hotline.FieldChatOptions, []byte{0x00, 0x01}),
					},
				},
			},
			want: []Transaction{
				{
					ClientID: 1,
					IsReply:  false,
					Type:     106,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("\r*** Testy McTest performed action")),
					},
				},
				{
					ClientID: 2,
					IsReply:  false,
					Type:     106,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("\r*** Testy McTest performed action")),
					},
				},
			},
		},
		{
			name: "does not send chat msg as emote if FieldChatOptions is set to 0",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessSendChat)
							return bits
						}(),
					},
					UserName: []byte("Testy McTest"),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 1,
								},
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 2,
								},
							},
							)
							return &m
						}(),
					},
				},
				t: Transaction{
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("hello")),
						hotline.NewField(hotline.FieldChatOptions, []byte{0x00, 0x00}),
					},
				},
			},
			want: []Transaction{
				{
					ClientID: 1,
					Type:     106,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("\r Testy McTest:  hello")),
					},
				},
				{
					ClientID: 2,
					Type:     106,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("\r Testy McTest:  hello")),
					},
				},
			},
		},
		{
			name: "only sends chat msg to clients with AccessReadChat permission",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessSendChat)
							return bits
						}(),
					},
					UserName: []byte{0x00, 0x01},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									Account: &Account{
										Access: func() hotline.AccessBitmap {
											var bits hotline.AccessBitmap
											bits.Set(hotline.AccessReadChat)
											return bits
										}(),
									},
									ID: 1,
								},
								{
									Account: &Account{},
									ID:      2,
								},
							},
							)
							return &m
						}(),
					},
				},
				t: Transaction{
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("hai")),
					},
				},
			},
			want: []Transaction{
				{
					ClientID: 1,
					Type:     106,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte{0x0d, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x00, 0x01, 0x3a, 0x20, 0x20, 0x68, 0x61, 0x69}),
					},
				},
			},
		},
		{
			name: "only sends private chat msg to members of private chat",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessSendChat)
							return bits
						}(),
					},
					UserName: []byte{0x00, 0x01},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ChatMgr: func() *MockChatManager {
							m := MockChatManager{}
							m.On("Members", hotline.ChatID(1)).Return([]*ClientConn{
								{
									ID: 1,
								},
								{
									ID: 2,
								},
							})
							m.On("GetSubject").Return("unset")
							return &m
						}(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{
								{
									Account: &Account{
										Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
									},
									ID: 1,
								},
								{
									Account: &Account{
										Access: hotline.AccessBitmap{0, 0, 0, 0, 0, 0, 0, 0},
									},
									ID: 2,
								},
								{
									Account: &Account{
										Access: hotline.AccessBitmap{0, 0, 0, 0, 0, 0, 0, 0},
									},
									ID: 3,
								},
							},
							)
							return &m
						}(),
					},
				},
				t: Transaction{
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("hai")),
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 1}),
					},
				},
			},
			want: []Transaction{
				{
					ClientID: 1,
					Type:     106,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 1}),
						hotline.NewField(hotline.FieldData, []byte{0x0d, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x00, 0x01, 0x3a, 0x20, 0x20, 0x68, 0x61, 0x69}),
					},
				},
				{
					ClientID: 2,
					Type:     106,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 1}),
						hotline.NewField(hotline.FieldData, []byte{0x0d, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x20, 0x00, 0x01, 0x3a, 0x20, 0x20, 0x68, 0x61, 0x69}),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HandleChatSend(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.want, got)
		})
	}
}

func TestHandleSendInstantMsg(t *testing.T) {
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
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to send private messages.")),
					},
				},
			},
		},
		{
			name: "when client 1 sends a message to client 2",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessSendPrivMsg)
							return bits
						}(),
					},
					ID:       1,
					UserName: []byte("User1"),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(2)).Return(&ClientConn{
								AutoReply: []byte(nil),
								Flags:     0,
							},
							)
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSendInstantMsg,
					1,
					hotline.NewField(hotline.FieldData, []byte("hai")),
					hotline.NewField(hotline.FieldUserID, []byte{0, 2}),
				),
			},
			wantRes: []Transaction{
				NewTransaction(
					hotline.TranServerMsg,
					2,
					hotline.NewField(hotline.FieldData, []byte("hai")),
					hotline.NewField(hotline.FieldUserName, []byte("User1")),
					hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
					hotline.NewField(hotline.FieldOptions, []byte{0, 1}),
				),
				{
					ClientID: 1,
					IsReply:  true,
					Fields:   []hotline.Field(nil),
				},
			},
		},
		{
			name: "when client 2 has autoreply enabled",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessSendPrivMsg)
							return bits
						}(),
					},
					ID:       1,
					UserName: []byte("User1"),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(2)).Return(&ClientConn{
								Flags:     0,
								ID:        2,
								UserName:  []byte("User2"),
								AutoReply: []byte("autohai"),
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSendInstantMsg,
					1,
					hotline.NewField(hotline.FieldData, []byte("hai")),
					hotline.NewField(hotline.FieldUserID, []byte{0, 2}),
				),
			},
			wantRes: []Transaction{
				NewTransaction(
					hotline.TranServerMsg,
					2,
					hotline.NewField(hotline.FieldData, []byte("hai")),
					hotline.NewField(hotline.FieldUserName, []byte("User1")),
					hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
					hotline.NewField(hotline.FieldOptions, []byte{0, 1}),
				),
				NewTransaction(
					hotline.TranServerMsg,
					1,
					hotline.NewField(hotline.FieldData, []byte("autohai")),
					hotline.NewField(hotline.FieldUserName, []byte("User2")),
					hotline.NewField(hotline.FieldUserID, []byte{0, 2}),
					hotline.NewField(hotline.FieldOptions, []byte{0, 1}),
				),
				{
					ClientID: 1,
					IsReply:  true,
					Fields:   []hotline.Field(nil),
				},
			},
		},
		{
			name: "when client 2 has refuse private messages enabled",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessSendPrivMsg)
							return bits
						}(),
					},
					ID:       1,
					UserName: []byte("User1"),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(2)).Return(&ClientConn{
								Flags:    65535,
								ID:       2,
								UserName: []byte("User2"),
							},
							)
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranSendInstantMsg,
					1,
					hotline.NewField(hotline.FieldData, []byte("hai")),
					hotline.NewField(hotline.FieldUserID, []byte{0, 2}),
				),
			},
			wantRes: []Transaction{
				NewTransaction(
					hotline.TranServerMsg,
					1,
					hotline.NewField(hotline.FieldData, []byte("User2 does not accept private messages.")),
					hotline.NewField(hotline.FieldUserName, []byte("User2")),
					hotline.NewField(hotline.FieldUserID, []byte{0, 2}),
					hotline.NewField(hotline.FieldOptions, []byte{0, 2}),
				),
				{
					ClientID: 1,
					IsReply:  true,
					Fields:   []hotline.Field(nil),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleSendInstantMsg(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleInviteNewChat(t *testing.T) {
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
				},
				t: NewTransaction(hotline.TranInviteNewChat, 1),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to request private chat.")),
					},
				},
			},
		},
		{
			name: "when userA invites userB to new private chat",
			args: args{
				cc: &ClientConn{
					ID: 1,
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessOpenChat)
							return bits
						}(),
					},
					UserName: []byte("UserA"),
					Icon:     []byte{0, 1},
					Flags:    0,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(2)).Return(&ClientConn{
								ID:       2,
								UserName: []byte("UserB"),
							})
							return &m
						}(),
						ChatMgr: func() *MockChatManager {
							m := MockChatManager{}
							m.On("New", mock.AnythingOfType("*mobius.ClientConn")).Return(hotline.ChatID(1392376839))
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranInviteNewChat, 1,
					hotline.NewField(hotline.FieldUserID, []byte{0, 2}),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 2,
					Type:     113,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0x52, 0xfd, 0xfc, 0x07}),
						hotline.NewField(hotline.FieldUserName, []byte("UserA")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
					},
				},
				{
					ClientID: 1,
					IsReply:  true,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0x52, 0xfd, 0xfc, 0x07}),
						hotline.NewField(hotline.FieldUserName, []byte("UserA")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 0}),
					},
				},
			},
		},
		{
			name: "when userA invites userB to new private chat, but UserB has refuse private chat enabled",
			args: args{
				cc: &ClientConn{
					ID: 1,
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessOpenChat)
							return bits
						}(),
					},
					UserName: []byte("UserA"),
					Icon:     []byte{0, 1},
					Flags:    0,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(2)).Return(&ClientConn{
								ID:       2,
								Icon:     []byte{0, 1},
								UserName: []byte("UserB"),
								Flags:    65535,
							})
							return &m
						}(),
						ChatMgr: func() *MockChatManager {
							m := MockChatManager{}
							m.On("New", mock.AnythingOfType("*mobius.ClientConn")).Return(hotline.ChatID(1392376839))
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranInviteNewChat, 1,
					hotline.NewField(hotline.FieldUserID, []byte{0, 2}),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					Type:     104,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("UserB does not accept private chats.")),
						hotline.NewField(hotline.FieldUserName, []byte("UserB")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 2}),
						hotline.NewField(hotline.FieldOptions, []byte{0, 2}),
					},
				},
				{
					ClientID: 1,
					IsReply:  true,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0x52, 0xfd, 0xfc, 0x07}),
						hotline.NewField(hotline.FieldUserName, []byte("UserA")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 0}),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			gotRes := HandleInviteNewChat(tt.args.cc, &tt.args.t)

			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleJoinChat(t *testing.T) {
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
			name: "joins private chat and notifies existing members",
			args: args{
				cc: &ClientConn{
					UserName: []byte("NewUser"),
					ID:       3,
					Icon:     []byte{0, 5},
					Flags:    1,
					Account: &Account{
						Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ChatMgr: func() *MockChatManager {
							m := MockChatManager{}
							// Mock existing members before join
							m.On("Members", hotline.ChatID(1)).Return([]*ClientConn{
								{
									UserName: []byte("User1"),
									ID:       1,
									Icon:     []byte{0, 2},
									Flags:    0,
								},
								{
									UserName: []byte("User2"),
									ID:       2,
									Icon:     []byte{0, 3},
									Flags:    0,
								},
							})
							// Mock join operation
							m.On("Join", hotline.ChatID(1), mock.AnythingOfType("*mobius.ClientConn")).Return()
							// Mock members after join (including new user)
							m.On("Members", hotline.ChatID(1)).Return([]*ClientConn{
								{
									UserName: []byte("User1"),
									ID:       1,
									Icon:     []byte{0, 2},
									Flags:    0,
								},
								{
									UserName: []byte("User2"),
									ID:       2,
									Icon:     []byte{0, 3},
									Flags:    0,
								},
								{
									UserName: []byte("NewUser"),
									ID:       3,
									Icon:     []byte{0, 5},
									Flags:    1,
								},
							})
							// Mock chat subject
							m.On("GetSubject", hotline.ChatID(1)).Return("Test Chat Room")
							return &m
						}(),
					},
				},
				t: Transaction{
					Type: 116, // TranJoinChat
					ID:   1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 1}),
					},
				},
			},
			want: []Transaction{
				// Notification to existing member 1
				{
					ClientID: 1,
					Type:     117, // TranNotifyChatChangeUser
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserName, []byte("NewUser")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 3}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 5}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 1}),
					},
				},
				// Notification to existing member 2
				{
					ClientID: 2,
					Type:     117, // TranNotifyChatChangeUser
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserName, []byte("NewUser")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 3}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 5}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 1}),
					},
				},
				// Reply to joining user
				{
					ClientID: 3,
					IsReply:  true,
					Type:     0, // Reply type is [0, 0]
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatSubject, []byte("Test Chat Room")),
						// User1 info
						hotline.NewField(hotline.FieldUsernameWithInfo, []byte{
							0x00, 0x01, // User ID
							0x00, 0x02, // Icon ID
							0x00, 0x00, // Flags
							0x00, 0x05, // Username length
							0x55, 0x73, 0x65, 0x72, 0x31, // "User1"
						}),
						// User2 info
						hotline.NewField(hotline.FieldUsernameWithInfo, []byte{
							0x00, 0x02, // User ID
							0x00, 0x03, // Icon ID
							0x00, 0x00, // Flags
							0x00, 0x05, // Username length
							0x55, 0x73, 0x65, 0x72, 0x32, // "User2"
						}),
					},
				},
			},
		},
		{
			name: "joins empty private chat",
			args: args{
				cc: &ClientConn{
					UserName: []byte("OnlyUser"),
					ID:       1,
					Icon:     []byte{0, 1},
					Flags:    0,
					Account: &Account{
						Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255},
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ChatMgr: func() *MockChatManager {
							m := MockChatManager{}
							// Mock empty chat before join
							m.On("Members", hotline.ChatID(2)).Return([]*ClientConn{})
							// Mock join operation
							m.On("Join", hotline.ChatID(2), mock.AnythingOfType("*mobius.ClientConn")).Return()
							// Mock members after join
							m.On("Members", hotline.ChatID(2)).Return([]*ClientConn{
								{
									UserName: []byte("OnlyUser"),
									ID:       1,
									Icon:     []byte{0, 1},
									Flags:    0,
								},
							})
							// Mock chat subject
							m.On("GetSubject", hotline.ChatID(2)).Return("Empty Chat")
							return &m
						}(),
					},
				},
				t: Transaction{
					Type: 116, // TranJoinChat
					ID:   2,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 2}),
					},
				},
			},
			want: []Transaction{
				// Only reply to joining user (no existing members to notify)
				{
					ClientID: 1,
					IsReply:  true,
					Type:     0, // Reply type is [0, 0]
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatSubject, []byte("Empty Chat")),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HandleJoinChat(tt.args.cc, &tt.args.t)
			if !TranAssertEqual(t, tt.want, got) {
				t.Errorf("HandleJoinChat() got = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHandleRejectChatInvite(t *testing.T) {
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
			name: "rejects invite and notifies chat members",
			args: args{
				cc: &ClientConn{
					UserName: []byte("RejectUser"),
					ID:       3,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ChatMgr: func() *MockChatManager {
							m := MockChatManager{}
							// Mock current members of the chat
							m.On("Members", hotline.ChatID(1)).Return([]*ClientConn{
								{
									UserName: []byte("Member1"),
									ID:       1,
								},
								{
									UserName: []byte("Member2"),
									ID:       2,
								},
							})
							return &m
						}(),
					},
				},
				t: Transaction{
					Type: 114, // TranRejectChatInvite
					ID:   1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 1}),
					},
				},
			},
			want: []Transaction{
				// Notification to member 1
				{
					ClientID: 1,
					Type:     106, // TranChatMsg
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("RejectUser declined invitation to chat")),
					},
				},
				// Notification to member 2
				{
					ClientID: 2,
					Type:     106, // TranChatMsg
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("RejectUser declined invitation to chat")),
					},
				},
			},
		},
		{
			name: "rejects invite to empty chat",
			args: args{
				cc: &ClientConn{
					UserName: []byte("LoneRejecter"),
					ID:       1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ChatMgr: func() *MockChatManager {
							m := MockChatManager{}
							// Mock empty chat (no members)
							m.On("Members", hotline.ChatID(2)).Return([]*ClientConn{})
							return &m
						}(),
					},
				},
				t: Transaction{
					Type: 114, // TranRejectChatInvite
					ID:   2,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 2}),
					},
				},
			},
			want: []Transaction{
				// No notifications (no members to notify)
			},
		},
		{
			name: "rejects invite with single member",
			args: args{
				cc: &ClientConn{
					UserName: []byte("Shy"),
					ID:       2,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ChatMgr: func() *MockChatManager {
							m := MockChatManager{}
							// Mock chat with single member
							m.On("Members", hotline.ChatID(3)).Return([]*ClientConn{
								{
									UserName: []byte("OnlyMember"),
									ID:       1,
								},
							})
							return &m
						}(),
					},
				},
				t: Transaction{
					Type: 114, // TranRejectChatInvite
					ID:   3,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 3}),
					},
				},
			},
			want: []Transaction{
				// Notification to the single member
				{
					ClientID: 1,
					Type:     106, // TranChatMsg
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("Shy declined invitation to chat")),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HandleRejectChatInvite(tt.args.cc, &tt.args.t)
			if !TranAssertEqual(t, tt.want, got) {
				t.Errorf("HandleRejectChatInvite() got = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHandleInviteToChat(t *testing.T) {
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
			name: "invites user to chat successfully",
			args: args{
				cc: &ClientConn{
					UserName: []byte("Inviter"),
					ID:       1,
					Icon:     []byte{0, 2},
					Flags:    3,
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							access := hotline.AccessBitmap{}
							access.Set(hotline.AccessOpenChat)
							return access
						}(),
					},
					Server: &Server{
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(5)).Return(&ClientConn{ID: 5, UserName: []byte("Invitee")})
							return &m
						}(),
					},
				},
				t: Transaction{
					Type: 113, // TranInviteToChat
					ID:   1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserID, []byte{0, 5}),
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 10}),
					},
				},
			},
			want: []Transaction{
				// Invite sent to target user
				{
					ClientID: 5,
					Type:     113, // TranInviteToChat
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserName, []byte("Inviter")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
					},
				},
				// Reply to inviting user
				{
					ClientID: 1,
					IsReply:  true,
					Type:     0, // Reply type is [0, 0]
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserName, []byte("Inviter")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 2}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 3}),
					},
				},
			},
		},
		{
			name: "tells the inviter when the target refuses private chats",
			args: args{
				cc: &ClientConn{
					UserName: []byte("Inviter"),
					ID:       1,
					Icon:     []byte{0, 2},
					Flags:    3,
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							access := hotline.AccessBitmap{}
							access.Set(hotline.AccessOpenChat)
							return access
						}(),
					},
					Server: &Server{
						ClientMgr: func() *MockClientMgr {
							target := &ClientConn{ID: 5, UserName: []byte("Invitee")}
							target.SetFlag(hotline.UserFlagRefusePChat, true)
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(5)).Return(target)
							return &m
						}(),
					},
				},
				t: Transaction{
					Type: 113, // TranInviteToChat
					ID:   1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserID, []byte{0, 5}),
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 10}),
					},
				},
			},
			want: []Transaction{
				{
					ClientID: 1,
					Type:     104, // TranServerMsg
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("Invitee does not accept private chats.")),
						hotline.NewField(hotline.FieldUserName, []byte("Invitee")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 5}),
						hotline.NewField(hotline.FieldOptions, []byte{0, 2}),
					},
				},
				{
					ClientID: 1,
					IsReply:  true,
					Type:     0,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserName, []byte("Inviter")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 1}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 2}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 3}),
					},
				},
			},
		},
		{
			name: "returns error when the target is not connected",
			args: args{
				cc: &ClientConn{
					UserName: []byte("Inviter"),
					ID:       1,
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							access := hotline.AccessBitmap{}
							access.Set(hotline.AccessOpenChat)
							return access
						}(),
					},
					Server: &Server{
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(5)).Return((*ClientConn)(nil))
							return &m
						}(),
					},
				},
				t: Transaction{
					Type: 113, // TranInviteToChat
					ID:   1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserID, []byte{0, 5}),
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 10}),
					},
				},
			},
			want: []Transaction{
				{
					ClientID:  1,
					IsReply:   true,
					Type:      0,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("User not found.")),
					},
				},
			},
		},
		{
			name: "returns error when user lacks permission",
			args: args{
				cc: &ClientConn{
					UserName: []byte("NoPermUser"),
					ID:       2,
					Account: &Account{
						Access: hotline.AccessBitmap{}, // No permissions
					},
				},
				t: Transaction{
					Type: 113, // TranInviteToChat
					ID:   2,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserID, []byte{0, 3}),
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 5}),
					},
				},
			},
			want: []Transaction{
				// Error reply to requesting user
				{
					ClientID:  2,
					IsReply:   true,
					Type:      0, // Reply type is [0, 0]
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to request private chat.")),
					},
				},
			},
		},
		{
			name: "invites to different chat room",
			args: args{
				cc: &ClientConn{
					UserName: []byte("Host"),
					ID:       10,
					Icon:     []byte{0, 15},
					Flags:    20,
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							access := hotline.AccessBitmap{}
							access.Set(hotline.AccessOpenChat)
							return access
						}(),
					},
					Server: &Server{
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("Get", hotline.ClientID(99)).Return(&ClientConn{ID: 99})
							return &m
						}(),
					},
				},
				t: Transaction{
					Type: 113, // TranInviteToChat
					ID:   3,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserID, []byte{0, 99}),
						hotline.NewField(hotline.FieldChatID, []byte{0, 0, 0, 25}),
					},
				},
			},
			want: []Transaction{
				// Invite sent to target user
				{
					ClientID: 99,
					Type:     113, // TranInviteToChat
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserName, []byte("Host")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 10}),
					},
				},
				// Reply to inviting user
				{
					ClientID: 10,
					IsReply:  true,
					Type:     0, // Reply type is [0, 0]
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldUserName, []byte("Host")),
						hotline.NewField(hotline.FieldUserID, []byte{0, 10}),
						hotline.NewField(hotline.FieldUserIconID, []byte{0, 15}),
						hotline.NewField(hotline.FieldUserFlags, []byte{0, 20}),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HandleInviteToChat(tt.args.cc, &tt.args.t)
			if !TranAssertEqual(t, tt.want, got) {
				t.Errorf("HandleInviteToChat() got = %v, want %v", got, tt.want)
			}
		})
	}
}

// A chat ID may come as 2 bytes as well as 4: a zero one means public chat, and another names a
// private chat, which the message is echoed to with its ID in 4 bytes.
func TestHandleChatSendReadsA2ByteChatID(t *testing.T) {
	var access hotline.AccessBitmap
	access.Set(hotline.AccessSendChat)
	access.Set(hotline.AccessReadChat)
	clients := NewMemClientMgr()
	chats := NewMemChatManager()
	sender := &ClientConn{Account: &Account{Access: access}, UserName: []byte("a")}
	other := &ClientConn{Account: &Account{Access: hotline.AccessBitmap{255, 255, 255, 255, 255, 255, 255, 255}}}
	srv := &Server{
		TextDecoder: charmap.Macintosh.NewDecoder(),
		TextEncoder: charmap.Macintosh.NewEncoder(),
		ClientMgr:   clients,
		ChatMgr:     chats,
	}
	sender.Server, other.Server = srv, srv
	clients.Add(sender)
	clients.Add(other)
	const chatID = hotline.ChatID(7) // small enough for 2 bytes
	chats.chats[chatID] = &PrivateChat{ClientConn: map[hotline.ClientID]*ClientConn{sender.ID: sender}}

	send := func(id []byte) []Transaction {
		tr := NewTransaction(hotline.TranChatSend, 0,
			hotline.NewField(hotline.FieldData, []byte("hi")),
			hotline.NewField(hotline.FieldChatID, id),
		)
		return HandleChatSend(sender, &tr)
	}

	public := send([]byte{0, 0})
	assert.Len(t, public, 2, "a zero 2-byte chat ID is public chat, to both users")

	private := send(binary.BigEndian.AppendUint16(nil, uint16(chatID)))
	require.Len(t, private, 1, "only the private chat's member")
	assert.Equal(t, sender.ID, private[0].ClientID)
	assert.Equal(t, chatID.Bytes(), private[0].Field(hotline.FieldChatID).Data)
}
