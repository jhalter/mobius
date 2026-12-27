package mobius

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/charmap"
)

func TestHandleGetMsgs(t *testing.T) {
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
			name: "returns news data",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsReadArt)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						MessageBoard: func() *mockReadWriteSeeker {
							m := mockReadWriteSeeker{}
							m.On("Seek", int64(0), 0).Return(int64(0), nil)
							m.On("Read", mock.AnythingOfType("[]uint8")).Run(func(args mock.Arguments) {
								arg := args.Get(0).([]uint8)
								copy(arg, "TEST")
							}).Return(4, io.EOF)
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranGetMsgs, 1,
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("TEST")),
					},
				},
			},
		},
		{
			name: "when ReadAll returns an error",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsReadArt)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						MessageBoard: func() *mockReadWriteSeeker {
							m := mockReadWriteSeeker{}
							m.On("Seek", int64(0), 0).Return(int64(0), nil)
							m.On("Read", mock.AnythingOfType("[]uint8")).Return(0, errors.New("read error"))
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranGetMsgs, 1,
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("Error reading message board.")),
					},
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
					hotline.TranGetMsgs, 1,
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedReadMessageBoard)),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleGetMsgs(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleDelNewsArt(t *testing.T) {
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
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedDeleteArticles)),
					},
				},
			},
		},
		{
			name: "when DeleteArticle returns an error",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsDeleteArt)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("DeleteArticle", []string{"test"}, uint32(1), false).Return(errors.New("write error"))
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranDelNewsArt, 1,
					hotline.NewField(hotline.FieldNewsPath,
						[]byte{
							0, 1,
							0, 0,
							4,
							0x74, 0x65, 0x73, 0x74,
						},
					),
					hotline.NewField(hotline.FieldNewsArtID, []byte{0, 0, 0, 1}),
				),
			},
			wantRes: []Transaction{
				{
					ClientID:  1,
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgDeleteArticleInvalid)),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleDelNewsArt(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

// When the news path is empty, the handler should return an error reply rather
// than silently discarding the request.
func TestHandleDelNewsItem_emptyPathReturnsError(t *testing.T) {
	cc := &ClientConn{
		ID:     1,
		Logger: NewTestLogger(),
		Server: &Server{
			TextDecoder: charmap.Macintosh.NewDecoder(),
			TextEncoder: charmap.Macintosh.NewEncoder(),
		},
	}
	tr := NewTransaction(hotline.TranDelNewsItem, 0)

	gotRes := HandleDelNewsItem(cc, &tr)

	wantRes := []Transaction{
		{
			ClientID:  1,
			IsReply:   true,
			ErrorCode: 1,
			Fields: []hotline.Field{
				hotline.NewField(hotline.FieldError, []byte(ErrMsgDeleteNewsItemNotFound)),
			},
		},
	}
	TranAssertEqual(t, wantRes, gotRes)
}

func TestHandleDelNewsItem(t *testing.T) {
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
			name: "when user does not have permission to delete a news category",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: hotline.AccessBitmap{},
					},
					ID: 1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("NewsItem", []string{"test"}).Return(NewsGrouping{
								Type: newsCategory,
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranDelNewsItem, 0,
					hotline.NewField(hotline.FieldNewsPath,
						[]byte{
							0, 1,
							0, 0,
							4,
							0x74, 0x65, 0x73, 0x74,
						},
					),
				),
			},
			wantRes: []Transaction{
				{
					ClientID:  1,
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to delete news categories.")),
					},
				},
			},
		},
		{
			name: "when user does not have permission to delete a news folder",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: hotline.AccessBitmap{},
					},
					ID: 1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("NewsItem", []string{"test"}).Return(NewsGrouping{
								Type: newsBundle,
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranDelNewsItem, 0,
					hotline.NewField(hotline.FieldNewsPath,
						[]byte{
							0, 1,
							0, 0,
							4,
							0x74, 0x65, 0x73, 0x74,
						},
					),
				),
			},
			wantRes: []Transaction{
				{
					ClientID:  1,
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedDeleteNewsBundles)),
					},
				},
			},
		},
		{
			name: "when user deletes a news folder",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsDeleteFldr)
							return bits
						}(),
					},
					ID: 1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("NewsItem", []string{"test"}).Return(NewsGrouping{Type: newsBundle})
							m.On("DeleteNewsItem", []string{"test"}).Return(nil)
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranDelNewsItem, 0,
					hotline.NewField(hotline.FieldNewsPath,
						[]byte{
							0, 1,
							0, 0,
							4,
							0x74, 0x65, 0x73, 0x74,
						},
					),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					IsReply:  true,
					Fields:   []hotline.Field{},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleDelNewsItem(tt.args.cc, &tt.args.t)

			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleTranOldPostNews(t *testing.T) {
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
						Access: hotline.AccessBitmap{},
					},
				},
				t: NewTransaction(
					hotline.TranOldPostNews, 1,
					hotline.NewField(hotline.FieldData, []byte("hai")),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedPostMessageBoard)),
					},
				},
			},
		},
		{
			name: "when user posts news update",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsPostArt)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Config: Config{
							NewsDateFormat: "",
						},
						ClientMgr: func() *MockClientMgr {
							m := MockClientMgr{}
							m.On("List").Return([]*ClientConn{})
							return &m
						}(),
						MessageBoard: func() *mockReadWriteSeeker {
							m := mockReadWriteSeeker{}
							m.On("Seek", int64(0), 0).Return(int64(0), nil)
							m.On("Read", mock.AnythingOfType("[]uint8")).Run(func(args mock.Arguments) {
								arg := args.Get(0).([]uint8)
								copy(arg, "TEST")
							}).Return(4, io.EOF)
							m.On("Write", mock.AnythingOfType("[]uint8")).Return(3, nil)
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranOldPostNews, 1,
					hotline.NewField(hotline.FieldData, []byte("hai")),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleTranOldPostNews(tt.args.cc, &tt.args.t)

			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleGetNewsArtData(t *testing.T) {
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
				cc: &ClientConn{Account: &Account{}},
				t: NewTransaction(
					hotline.TranGetNewsArtData, 1,
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedReadArticles)),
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
							bits.Set(hotline.AccessNewsReadArt)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("GetArticle", []string{"Example Category"}, uint32(1)).Return(&NewsArticle{
								Title:         "title",
								Poster:        "poster",
								Date:          [8]byte{},
								PrevArt:       [4]byte{0, 0, 0, 1},
								NextArt:       [4]byte{0, 0, 0, 2},
								ParentArt:     [4]byte{0, 0, 0, 3},
								FirstChildArt: [4]byte{0, 0, 0, 4},
								DataFlav:      []byte("text/plain"),
								Data:          "article data",
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranGetNewsArtData, 1,
					hotline.NewField(hotline.FieldNewsPath, []byte{
						// Example Category
						0x00, 0x01, 0x00, 0x00, 0x10, 0x45, 0x78, 0x61, 0x6d, 0x70, 0x6c, 0x65, 0x20, 0x43, 0x61, 0x74, 0x65, 0x67, 0x6f, 0x72, 0x79,
					}),
					hotline.NewField(hotline.FieldNewsArtID, []byte{0, 1}),
					hotline.NewField(hotline.FieldNewsArtDataFlav, []byte("text/plain")),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldNewsArtData, []byte("article data")),
						hotline.NewField(hotline.FieldNewsArtPrevArt, []byte{0, 1}),
						hotline.NewField(hotline.FieldNewsArtNextArt, []byte{0, 2}),
						hotline.NewField(hotline.FieldNewsArtParentArt, []byte{0, 3}),
						hotline.NewField(hotline.FieldNewsArt1stChildArt, []byte{0, 4}),
						hotline.NewField(hotline.FieldNewsArtTitle, []byte("title")),
						hotline.NewField(hotline.FieldNewsArtPoster, []byte("poster")),
						hotline.NewField(hotline.FieldNewsArtDataFlav, []byte("text/plain")),
						hotline.NewField(hotline.FieldNewsArtDate, []byte{0, 0, 0, 0, 0, 0, 0, 0}),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleGetNewsArtData(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleGetNewsArtNameList(t *testing.T) {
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
					hotline.TranGetNewsArtNameList, 1,
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					Type:      0,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedReadArticles)),
					},
				},
			},
		},
		{
			name: "when user has required access",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsReadArt)
							return bits
						}(),
					},
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("ListArticles", []string{"Example Category"}).Return(hotline.NewsArticleList{}, nil)
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranGetNewsArtNameList,
					1,
					hotline.NewField(hotline.FieldNewsPath, []byte{
						0x00, 0x01, 0x00, 0x00, 0x10, 0x45, 0x78, 0x61, 0x6d, 0x70, 0x6c, 0x65, 0x20, 0x43, 0x61, 0x74, 0x65, 0x67, 0x6f, 0x72, 0x79,
					}),
				),
			},
			wantRes: []Transaction{
				{
					IsReply: true,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldNewsArtListData, []byte{
							0x00, 0x00, 0x00, 0x00,
							0x00, 0x00, 0x00, 0x00,
							0x00,
							0x00,
						}),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleGetNewsArtNameList(tt.args.cc, &tt.args.t)

			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleNewNewsFldr(t *testing.T) {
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
					hotline.TranGetNewsArtNameList, 1,
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					Type:      0,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedCreateNewsBundles)),
					},
				},
			},
		},
		{
			name: "with a valid request",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsCreateFldr)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("CreateGrouping", []string{"test"}, "testFolder", newsBundle).Return(nil)
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranGetNewsArtNameList, 1,
					hotline.NewField(hotline.FieldFileName, []byte("testFolder")),
					hotline.NewField(hotline.FieldNewsPath,
						[]byte{
							0, 1,
							0, 0,
							4,
							0x74, 0x65, 0x73, 0x74,
						},
					),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					IsReply:  true,
					Fields:   []hotline.Field{},
				},
			},
		},
		{
			name: "when CreateGrouping returns an error",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsCreateFldr)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("CreateGrouping", []string{"test"}, "testFolder", newsBundle).Return(errors.New("write error"))
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranGetNewsArtNameList, 1,
					hotline.NewField(hotline.FieldFileName, []byte("testFolder")),
					hotline.NewField(hotline.FieldNewsPath,
						[]byte{
							0, 1,
							0, 0,
							4,
							0x74, 0x65, 0x73, 0x74,
						},
					),
				),
			},
			wantRes: []Transaction{
				{
					ClientID:  1,
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(macText(ErrMsgCreateBundleTemplate, "testFolder", failureReason(errors.New("write error"))))),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleNewNewsFldr(tt.args.cc, &tt.args.t)

			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandlePostNewsArt(t *testing.T) {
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
					hotline.TranPostNewsArt,
					0,
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedPostArticles)),
					},
				},
			},
		},
		{
			name: "with required permission",
			args: args{
				cc: &ClientConn{
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("PostArticle", []string{"www"}, uint32(0), mock.AnythingOfType("NewsArticle")).Return(nil)
							return &m
						}(),
					},
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsPostArt)
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranPostNewsArt,
					0,
					hotline.NewField(hotline.FieldNewsPath, []byte{0x00, 0x01, 0x00, 0x00, 0x03, 0x77, 0x77, 0x77}),
					hotline.NewField(hotline.FieldNewsArtID, []byte{0x00, 0x00, 0x00, 0x00}),
					hotline.NewField(hotline.FieldNewsArtData, []byte("text")),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 0,
					Fields:    []hotline.Field{},
				},
			},
		},
		{
			name: "when PostArticle returns an error",
			args: args{
				cc: &ClientConn{
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("PostArticle", []string{"www"}, uint32(0), mock.AnythingOfType("NewsArticle")).Return(errors.New("write error"))
							return &m
						}(),
					},
					Logger: NewTestLogger(),
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsPostArt)
							return bits
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranPostNewsArt,
					0,
					hotline.NewField(hotline.FieldNewsPath, []byte{0x00, 0x01, 0x00, 0x00, 0x03, 0x77, 0x77, 0x77}),
					hotline.NewField(hotline.FieldNewsArtID, []byte{0x00, 0x00, 0x00, 0x00}),
					hotline.NewField(hotline.FieldNewsArtData, []byte("text")),
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgPostArticleInvalid)),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			TranAssertEqual(t, tt.wantRes, HandlePostNewsArt(tt.args.cc, &tt.args.t))
		})
	}
}

func TestHandleNewNewsCat(t *testing.T) {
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
					hotline.TranNewNewsCat, 1,
				),
			},
			wantRes: []Transaction{
				{
					IsReply:   true,
					Type:      0,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedCreateNewsCategories)),
					},
				},
			},
		},
		{
			name: "when CreateGrouping returns an error",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsCreateCat)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("CreateGrouping", []string{"test"}, "TestCat", newsCategory).Return(errors.New("write error"))
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranNewNewsCat, 1,
					hotline.NewField(hotline.FieldNewsCatName, []byte("TestCat")),
					hotline.NewField(hotline.FieldNewsPath,
						[]byte{
							0, 1,
							0, 0,
							4,
							0x74, 0x65, 0x73, 0x74,
						},
					),
				),
			},
			wantRes: []Transaction{
				{
					ClientID:  1,
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(macText(ErrMsgCreateCategoryTemplate, "TestCat", failureReason(errors.New("write error"))))),
					},
				},
			},
		},
		{
			name: "with a valid request",
			args: args{
				cc: &ClientConn{
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsCreateCat)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     1,
					Server: &Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("CreateGrouping", []string{"test"}, "TestCat", newsCategory).Return(nil)
							return &m
						}(),
					},
				},
				t: NewTransaction(
					hotline.TranNewNewsCat, 1,
					hotline.NewField(hotline.FieldNewsCatName, []byte("TestCat")),
					hotline.NewField(hotline.FieldNewsPath,
						[]byte{
							0, 1,
							0, 0,
							4,
							0x74, 0x65, 0x73, 0x74,
						},
					),
				),
			},
			wantRes: []Transaction{
				{
					ClientID: 1,
					IsReply:  true,
					Fields:   []hotline.Field{},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRes := HandleNewNewsCat(tt.args.cc, &tt.args.t)

			TranAssertEqual(t, tt.wantRes, gotRes)
		})
	}
}

func TestHandleGetNewsCatNameList(t *testing.T) {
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
			name: "without news read access returns error",
			args: args{
				cc: &ClientConn{
					Account: &Account{Access: hotline.AccessBitmap{}},
					ID:      1,
				},
				t: NewTransaction(hotline.TranGetNewsCatNameList, 1),
			},
			want: []Transaction{
				{
					ClientID:  1,
					IsReply:   true,
					ErrorCode: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedReadArticles)),
					},
				},
			},
		},
		{
			name: "with access returns news categories",
			args: args{
				cc: &ClientConn{
					Version:     190,
					SentVersion: true,
					Account: &Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsReadArt)
							return bits
						}(),
					},
					ID:     1,
					Logger: slog.New(slog.NewTextHandler(os.Stdout, nil)),
					Server: &Server{
						ThreadedNewsMgr: func() *MockThreadNewsMgr {
							m := MockThreadNewsMgr{}
							m.On("GetCategories", []string{}).Return([]NewsGrouping{
								{
									Type: newsBundle,
									Name: "Test Bundle",
								},
							})
							return &m
						}(),
					},
				},
				t: NewTransaction(hotline.TranGetNewsCatNameList, 1),
			},
			want: []Transaction{
				{
					ClientID: 1,
					IsReply:  true,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldNewsCatListData15, []byte{
							0x00, 0x02, // Type: bundle
							0x00, 0x00, // Count: 0 articles+subcats
							0x0b,                                                             // Name length: 11
							0x54, 0x65, 0x73, 0x74, 0x20, 0x42, 0x75, 0x6e, 0x64, 0x6c, 0x65, // "Test Bundle"
						}),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HandleGetNewsCatNameList(tt.args.cc, &tt.args.t)
			TranAssertEqual(t, tt.want, got)
		})
	}
}

// New message board posts reach only clients allowed to read the message board.
func TestHandleTranOldPostNews_NotifiesOnlyReaders(t *testing.T) {
	reader := &ClientConn{ID: 2, Account: &Account{}}
	reader.Account.Access.Set(hotline.AccessNewsReadArt)
	nonReader := &ClientConn{ID: 3, Account: &Account{}}

	clients := &MockClientMgr{}
	clients.On("List").Return([]*ClientConn{reader, nonReader})
	board := &mockReadWriteSeeker{}
	board.On("Write", mock.AnythingOfType("[]uint8")).Return(3, nil)

	poster := &ClientConn{
		ID:      1,
		Account: &Account{},
		Server:  &Server{ClientMgr: clients, MessageBoard: board},
	}
	poster.Account.Access.Set(hotline.AccessNewsPostArt)

	tr := NewTransaction(hotline.TranOldPostNews, 1, hotline.NewField(hotline.FieldData, []byte("hai")))
	res := HandleTranOldPostNews(poster, &tr)

	var notified []hotline.ClientID
	for _, r := range res {
		if r.Type == hotline.TranNewMsg {
			notified = append(notified, r.ClientID)
		}
	}
	assert.Equal(t, []hotline.ClientID{reader.ID}, notified)
	assert.True(t, res[0].IsReply, "the reply comes before the post is sent round")
}

// encodeTestNewsPath builds a news path field value: a 2-byte count, then each part as two
// reserved bytes, a 1-byte length and the name.
func encodeTestNewsPath(parts ...string) []byte {
	b := []byte{0, byte(len(parts))}
	for _, p := range parts {
		b = append(b, 0, 0, byte(len(p)))
		b = append(b, p...)
	}
	return b
}

// newsHandlerConn returns a session with the given access, backed by real threaded news.
func newsHandlerConn(tn *ThreadedNewsYAML, userName string, access ...hotline.Access) *ClientConn {
	var bits hotline.AccessBitmap
	for _, a := range access {
		bits.Set(a)
	}
	return &ClientConn{
		Account:  &Account{Access: bits},
		UserName: []byte(userName),
		Logger:   NewTestLogger(),
		Server:   &Server{ThreadedNewsMgr: tn, TextEncoder: charmap.Macintosh.NewEncoder()},
	}
}

func errReplyText(t *testing.T, res []Transaction) string {
	t.Helper()
	require.Len(t, res, 1)
	require.Equal(t, uint32(1), res[0].ErrorCode)
	return string(res[0].Field(hotline.FieldError).Data)
}

func TestHandlePostNewsArt_RefusesWithoutChangingNews(t *testing.T) {
	long := strings.Repeat("x", maxNewsStringBytes+1)
	tests := []struct {
		name    string
		path    []string
		title   string
		wantErr string
	}{
		{name: "category that does not exist", path: []string{"Missing"}, title: "junk", wantErr: ErrMsgPostArticleCategoryNotFound},
		{name: "category in a bundle that does not exist", path: []string{"Archive", "Missing"}, title: "junk", wantErr: ErrMsgPostArticleCategoryNotFound},
		{name: "bundle", path: []string{"Archive"}, title: "junk", wantErr: ErrMsgPostArticleCategoryNotFound},
		{name: "title over 255 bytes", path: []string{"General"}, title: long, wantErr: ErrMsgNewsArticleTitleTooLong},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tn := newTestThreadedNews(t)
			before := readNewsFile(t, tn)
			cc := newsHandlerConn(tn, "guest", hotline.AccessNewsPostArt)

			tran := NewTransaction(hotline.TranPostNewsArt, 0,
				hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath(tt.path...)),
				hotline.NewField(hotline.FieldNewsArtID, []byte{0, 0, 0, 0}),
				hotline.NewField(hotline.FieldNewsArtTitle, []byte(tt.title)),
				hotline.NewField(hotline.FieldNewsArtData, []byte("body")),
			)
			assert.Equal(t, tt.wantErr, errReplyText(t, HandlePostNewsArt(cc, &tran)))
			assert.Equal(t, before, readNewsFile(t, tn))
		})
	}
}

func TestHandlePostNewsArt_CategoryFull(t *testing.T) {
	tn := newTestThreadedNews(t)
	long := strings.Repeat("x", maxNewsStringBytes)
	cc := newsHandlerConn(tn, long, hotline.AccessNewsPostArt)

	var res []Transaction
	for i := 0; i < 200; i++ {
		tran := NewTransaction(hotline.TranPostNewsArt, 0,
			hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath("General")),
			hotline.NewField(hotline.FieldNewsArtID, []byte{0, 0, 0, 0}),
			hotline.NewField(hotline.FieldNewsArtTitle, []byte(long)),
			hotline.NewField(hotline.FieldNewsArtData, []byte("text")),
		)
		res = HandlePostNewsArt(cc, &tran)
		if res[0].ErrorCode != 0 {
			break
		}
	}
	assert.Equal(t, ErrMsgNewsCategoryFull, errReplyText(t, res))
}

func TestHandlePostNewsArt_PostsAndReplies(t *testing.T) {
	tn := newTestThreadedNews(t)
	cc := newsHandlerConn(tn, "poster", hotline.AccessNewsPostArt)

	post := func(parentID byte, title string) {
		t.Helper()
		tran := NewTransaction(hotline.TranPostNewsArt, 0,
			hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath("Archive", "Old News")),
			hotline.NewField(hotline.FieldNewsArtID, []byte{0, 0, 0, parentID}),
			hotline.NewField(hotline.FieldNewsArtTitle, []byte(title)),
			hotline.NewField(hotline.FieldNewsArtData, []byte("body")),
		)
		res := HandlePostNewsArt(cc, &tran)
		require.Len(t, res, 1)
		require.Equal(t, uint32(0), res[0].ErrorCode)
	}
	post(0, "New topic")
	post(2, "Reply")

	topic := tn.GetArticle([]string{"Archive", "Old News"}, 2)
	require.NotNil(t, topic)
	assert.Equal(t, "New topic", topic.Title)
	assert.Equal(t, "poster", topic.Poster)
	assert.Equal(t, [4]byte{0, 0, 0, 3}, topic.FirstChildArt)

	reply := tn.GetArticle([]string{"Archive", "Old News"}, 3)
	require.NotNil(t, reply)
	assert.Equal(t, [4]byte{0, 0, 0, 2}, reply.ParentArt)

	list, err := tn.ListArticles([]string{"Archive", "Old News"})
	require.NoError(t, err)
	assert.Equal(t, 3, len(list.Articles))
}

func TestHandleDelNewsArt_RefusesWithoutChangingNews(t *testing.T) {
	tests := []struct {
		name string
		path []string
		id   byte
		want string
	}{
		{name: "category that does not exist", path: []string{"Missing"}, id: 1, want: ErrMsgDeleteArticleCategoryNotFound},
		{name: "category in a bundle that does not exist", path: []string{"Archive", "Missing"}, id: 1, want: ErrMsgDeleteArticleCategoryNotFound},
		{name: "bundle", path: []string{"Archive"}, id: 1, want: ErrMsgDeleteArticleCategoryNotFound},
		{name: "article that does not exist", path: []string{"General"}, id: 99, want: ErrMsgDeleteArticleInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tn := newTestThreadedNews(t)
			before := readNewsFile(t, tn)
			cc := newsHandlerConn(tn, "admin", hotline.AccessNewsDeleteArt)

			tran := NewTransaction(hotline.TranDelNewsArt, 0,
				hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath(tt.path...)),
				hotline.NewField(hotline.FieldNewsArtID, []byte{0, 0, 0, tt.id}),
			)
			assert.Equal(t, tt.want, errReplyText(t, HandleDelNewsArt(cc, &tran)))
			assert.Equal(t, before, readNewsFile(t, tn))
		})
	}
}

func TestNewsPosterName(t *testing.T) {
	assert.Equal(t, "guest", newsPosterName([]byte("guest")))

	ascii := strings.Repeat("a", 300)
	assert.Equal(t, ascii[:maxNewsStringBytes], newsPosterName([]byte(ascii)))

	// 127 two-byte characters fill 254 bytes; the next one does not fit in the last byte.
	utf := strings.Repeat("é", 150)
	got := newsPosterName([]byte(utf))
	assert.Equal(t, strings.Repeat("é", 127), got)

	// Mac Roman bytes are not valid UTF-8 and are cut at exactly 255 bytes.
	macRoman := bytes.Repeat([]byte{0x8e}, 300)
	assert.Equal(t, string(macRoman[:maxNewsStringBytes]), newsPosterName(macRoman))
}

func TestHandleNewNewsGrouping_RefusesWithoutChangingNews(t *testing.T) {
	for _, tt := range []struct {
		name    string
		path    []string
		item    string
		handler HandlerFunc
		kind    hotline.TranType
		access  hotline.Access
		field   hotline.FieldType
		wantErr string
	}{
		{"category under a missing parent", []string{"Missing"}, "New", HandleNewNewsCat, hotline.TranNewNewsCat, hotline.AccessNewsCreateCat, hotline.FieldNewsCatName, macText(ErrMsgCreateCategoryNotFoundTemplate, "New")},
		{"category inside a category", []string{"General"}, "New", HandleNewNewsCat, hotline.TranNewNewsCat, hotline.AccessNewsCreateCat, hotline.FieldNewsCatName, macText(ErrMsgCreateCategoryNotFoundTemplate, "New")},
		{"category name over 255 bytes", nil, strings.Repeat("n", 256), HandleNewNewsCat, hotline.TranNewNewsCat, hotline.AccessNewsCreateCat, hotline.FieldNewsCatName, macText(ErrMsgCreateCategoryTemplate, strings.Repeat("n", 256), failureReason(ErrInvalidPath))},
		{"folder under a missing parent", []string{"Missing", "Deeper"}, "New", HandleNewNewsFldr, hotline.TranNewNewsFldr, hotline.AccessNewsCreateFldr, hotline.FieldFileName, macText(ErrMsgCreateBundleNotFoundTemplate, "New")},
		{"folder with an empty name", []string{"Archive"}, "", HandleNewNewsFldr, hotline.TranNewNewsFldr, hotline.AccessNewsCreateFldr, hotline.FieldFileName, macText(ErrMsgCreateBundleConflictTemplate, "")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tn := newTestThreadedNews(t)
			before := readNewsFile(t, tn)
			cc := newsHandlerConn(tn, "admin", tt.access)

			tran := NewTransaction(tt.kind, 0,
				hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath(tt.path...)),
				hotline.NewField(tt.field, []byte(tt.item)),
			)
			assert.Equal(t, tt.wantErr, errReplyText(t, tt.handler(cc, &tran)))
			assert.Equal(t, before, readNewsFile(t, tn))
		})
	}
}

func TestHandleDelNewsItem_MissingItems(t *testing.T) {
	del := func(cc *ClientConn, path ...string) []Transaction {
		tran := NewTransaction(hotline.TranDelNewsItem, 0,
			hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath(path...)))
		return HandleDelNewsItem(cc, &tran)
	}

	t.Run("refused without rewriting the news file", func(t *testing.T) {
		for _, path := range [][]string{{"Missing"}, {"Missing", "Deeper"}, {"Archive", "Missing"}} {
			tn := newTestThreadedNews(t)
			before := readNewsFile(t, tn)
			cc := newsHandlerConn(tn, "admin", hotline.AccessNewsDeleteCat, hotline.AccessNewsDeleteFldr)
			assert.Equal(t, ErrMsgDeleteNewsItemNotFound, errReplyText(t, del(cc, path...)), "%v", path)
			assert.Equal(t, before, readNewsFile(t, tn))
		}
	})

	t.Run("a client without delete access is told the same", func(t *testing.T) {
		tn := newTestThreadedNews(t)
		cc := newsHandlerConn(tn, "guest")
		assert.Equal(t, ErrMsgDeleteNewsItemNotFound, errReplyText(t, del(cc, "Missing")))
	})

	t.Run("an item saved without a type can still be deleted", func(t *testing.T) {
		tn := newTestThreadedNews(t)
		tn.ThreadedNews.Categories["Junk"] = NewsGrouping{}
		cc := newsHandlerConn(tn, "admin", hotline.AccessNewsDeleteFldr)
		res := del(cc, "Junk")
		require.Len(t, res, 1)
		assert.Zero(t, res[0].ErrorCode)
		assert.Zero(t, tn.NewsItem([]string{"Junk"}))
	})
}
