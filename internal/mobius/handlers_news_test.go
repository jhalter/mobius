package mobius

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/jhalter/mobius/hotline"
	"github.com/jhalter/mobius/hotline/hltest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/charmap"
)

func TestHandleGetMsgs(t *testing.T) {
	type args struct {
		cc *hotline.ClientConn
		t  hotline.Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []hotline.Transaction
	}{
		{
			name: "returns news data",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsReadArt)
							return bits
						}(),
					},
					Server: &hotline.Server{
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
				t: hotline.NewTransaction(
					hotline.TranGetMsgs, [2]byte{0, 1},
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply: 0x01,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldData, []byte("TEST")),
					},
				},
			},
		},
		{
			name: "when ReadAll returns an error",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsReadArt)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					Server: &hotline.Server{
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
				t: hotline.NewTransaction(
					hotline.TranGetMsgs, [2]byte{0, 1},
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("Error reading message board.")),
					},
				},
			},
		},
		{
			name: "when user does not have required permission",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: hotline.AccessBitmap{},
					},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						//Accounts: map[string]*Account{},
					},
				},
				t: hotline.NewTransaction(
					hotline.TranGetMsgs, [2]byte{0, 1},
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to read news.")),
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
		cc *hotline.ClientConn
		t  hotline.Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []hotline.Transaction
	}{
		{
			name: "without required permission",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranDelNewsArt,
					[2]byte{0, 0},
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to delete news articles.")),
					},
				},
			},
		},
		{
			name: "when DeleteArticle returns an error",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsDeleteArt)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     [2]byte{0, 1},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("DeleteArticle", []string{"test"}, uint32(1), false).Return(errors.New("write error"))
							return &m
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranDelNewsArt, [2]byte{0, 1},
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
			wantRes: []hotline.Transaction{
				{
					ClientID:  [2]byte{0, 1},
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("Error deleting news article.")),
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
	cc := &hotline.ClientConn{
		ID:     [2]byte{0, 1},
		Logger: NewTestLogger(),
		Server: &hotline.Server{
			TextDecoder: charmap.Macintosh.NewDecoder(),
			TextEncoder: charmap.Macintosh.NewEncoder(),
		},
	}
	tr := hotline.NewTransaction(hotline.TranDelNewsItem, [2]byte{})

	gotRes := HandleDelNewsItem(cc, &tr)

	wantRes := []hotline.Transaction{
		{
			ClientID:  [2]byte{0, 1},
			IsReply:   0x01,
			ErrorCode: [4]byte{0, 0, 0, 1},
			Fields: []hotline.Field{
				hotline.NewField(hotline.FieldError, []byte(ErrMsgDeleteNewsItem)),
			},
		},
	}
	TranAssertEqual(t, wantRes, gotRes)
}

func TestHandleDelNewsItem(t *testing.T) {
	type args struct {
		cc *hotline.ClientConn
		t  hotline.Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []hotline.Transaction
	}{
		{
			name: "when user does not have permission to delete a news category",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: hotline.AccessBitmap{},
					},
					ID: [2]byte{0, 1},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("NewsItem", []string{"test"}).Return(hotline.NewsCategoryListData15{
								Type: hotline.NewsCategory,
							})
							return &m
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranDelNewsItem, [2]byte{},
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
			wantRes: []hotline.Transaction{
				{
					ClientID:  [2]byte{0, 1},
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to delete news categories.")),
					},
				},
			},
		},
		{
			name: "when user does not have permission to delete a news folder",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: hotline.AccessBitmap{},
					},
					ID: [2]byte{0, 1},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("NewsItem", []string{"test"}).Return(hotline.NewsCategoryListData15{
								Type: hotline.NewsBundle,
							})
							return &m
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranDelNewsItem, [2]byte{},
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
			wantRes: []hotline.Transaction{
				{
					ClientID:  [2]byte{0, 1},
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to delete news folders.")),
					},
				},
			},
		},
		{
			name: "when user deletes a news folder",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsDeleteFldr)
							return bits
						}(),
					},
					ID: [2]byte{0, 1},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("NewsItem", []string{"test"}).Return(hotline.NewsCategoryListData15{Type: hotline.NewsBundle})
							m.On("DeleteNewsItem", []string{"test"}).Return(nil)
							return &m
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranDelNewsItem, [2]byte{},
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
			wantRes: []hotline.Transaction{
				{
					ClientID: [2]byte{0, 1},
					IsReply:  0x01,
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
		cc *hotline.ClientConn
		t  hotline.Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []hotline.Transaction
	}{
		{
			name: "when user does not have required permission",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: hotline.AccessBitmap{},
					},
				},
				t: hotline.NewTransaction(
					hotline.TranOldPostNews, [2]byte{0, 1},
					hotline.NewField(hotline.FieldData, []byte("hai")),
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to post news.")),
					},
				},
			},
		},
		{
			name: "when user posts news update",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsPostArt)
							return bits
						}(),
					},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						Config: hotline.Config{
							NewsDateFormat: "",
						},
						ClientMgr: func() *hltest.MockClientMgr {
							m := hltest.MockClientMgr{}
							m.On("List").Return([]*hotline.ClientConn{})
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
				t: hotline.NewTransaction(
					hotline.TranOldPostNews, [2]byte{0, 1},
					hotline.NewField(hotline.FieldData, []byte("hai")),
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply: 0x01,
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
		cc *hotline.ClientConn
		t  hotline.Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []hotline.Transaction
	}{
		{
			name: "when user does not have required permission",
			args: args{
				cc: &hotline.ClientConn{Account: &hotline.Account{}},
				t: hotline.NewTransaction(
					hotline.TranGetNewsArtData, [2]byte{0, 1},
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to read news.")),
					},
				},
			},
		},
		{
			name: "when user has required permission",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsReadArt)
							return bits
						}(),
					},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("GetArticle", []string{"Example Category"}, uint32(1)).Return(&hotline.NewsArtData{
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
				t: hotline.NewTransaction(
					hotline.TranGetNewsArtData, [2]byte{0, 1},
					hotline.NewField(hotline.FieldNewsPath, []byte{
						// Example Category
						0x00, 0x01, 0x00, 0x00, 0x10, 0x45, 0x78, 0x61, 0x6d, 0x70, 0x6c, 0x65, 0x20, 0x43, 0x61, 0x74, 0x65, 0x67, 0x6f, 0x72, 0x79,
					}),
					hotline.NewField(hotline.FieldNewsArtID, []byte{0, 1}),
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply: 1,
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldNewsArtTitle, []byte("title")),
						hotline.NewField(hotline.FieldNewsArtPoster, []byte("poster")),
						hotline.NewField(hotline.FieldNewsArtDate, []byte{0, 0, 0, 0, 0, 0, 0, 0}),
						hotline.NewField(hotline.FieldNewsArtPrevArt, []byte{0, 0, 0, 1}),
						hotline.NewField(hotline.FieldNewsArtNextArt, []byte{0, 0, 0, 2}),
						hotline.NewField(hotline.FieldNewsArtParentArt, []byte{0, 0, 0, 3}),
						hotline.NewField(hotline.FieldNewsArt1stChildArt, []byte{0, 0, 0, 4}),
						hotline.NewField(hotline.FieldNewsArtDataFlav, []byte("text/plain")),
						hotline.NewField(hotline.FieldNewsArtData, []byte("article data")),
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
		cc *hotline.ClientConn
		t  hotline.Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []hotline.Transaction
	}{
		{
			name: "when user does not have required permission",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						//Accounts: map[string]*Account{},
					},
				},
				t: hotline.NewTransaction(
					hotline.TranGetNewsArtNameList, [2]byte{0, 1},
				),
			},
			wantRes: []hotline.Transaction{
				{
					Flags:     0x00,
					IsReply:   0x01,
					Type:      [2]byte{0, 0},
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to read news.")),
					},
				},
			},
		},
		{
			name: "when user has required access",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsReadArt)
							return bits
						}(),
					},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("ListArticles", []string{"Example Category"}).Return(hotline.NewsArtListData{
								Name:        []byte{},
								Description: []byte{},
								NewsArtList: []byte{},
							}, nil)
							return &m
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranGetNewsArtNameList,
					[2]byte{0, 1},
					hotline.NewField(hotline.FieldNewsPath, []byte{
						0x00, 0x01, 0x00, 0x00, 0x10, 0x45, 0x78, 0x61, 0x6d, 0x70, 0x6c, 0x65, 0x20, 0x43, 0x61, 0x74, 0x65, 0x67, 0x6f, 0x72, 0x79,
					}),
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply: 0x01,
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
		cc *hotline.ClientConn
		t  hotline.Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []hotline.Transaction
	}{
		{
			name: "when user does not have required permission",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						//Accounts: map[string]*Account{},
					},
				},
				t: hotline.NewTransaction(
					hotline.TranGetNewsArtNameList, [2]byte{0, 1},
				),
			},
			wantRes: []hotline.Transaction{
				{
					Flags:     0x00,
					IsReply:   0x01,
					Type:      [2]byte{0, 0},
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to create news folders.")),
					},
				},
			},
		},
		{
			name: "with a valid request",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsCreateFldr)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     [2]byte{0, 1},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("CreateGrouping", []string{"test"}, "testFolder", hotline.NewsBundle).Return(nil)
							return &m
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranGetNewsArtNameList, [2]byte{0, 1},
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
			wantRes: []hotline.Transaction{
				{
					ClientID: [2]byte{0, 1},
					IsReply:  0x01,
					Fields:   []hotline.Field{},
				},
			},
		},
		{
			name: "when CreateGrouping returns an error",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsCreateFldr)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     [2]byte{0, 1},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("CreateGrouping", []string{"test"}, "testFolder", hotline.NewsBundle).Return(errors.New("write error"))
							return &m
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranGetNewsArtNameList, [2]byte{0, 1},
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
			wantRes: []hotline.Transaction{
				{
					ClientID:  [2]byte{0, 1},
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("Error creating news folder.")),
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
		cc *hotline.ClientConn
		t  hotline.Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []hotline.Transaction
	}{
		{
			name: "without required permission",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranPostNewsArt,
					[2]byte{0, 0},
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("You are not allowed to post news articles.")),
					},
				},
			},
		},
		{
			name: "with required permission",
			args: args{
				cc: &hotline.ClientConn{
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("PostArticle", []string{"www"}, uint32(0), mock.AnythingOfType("hotline.NewsArtData")).Return(nil)
							return &m
						}(),
					},
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsPostArt)
							return bits
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranPostNewsArt,
					[2]byte{0, 0},
					hotline.NewField(hotline.FieldNewsPath, []byte{0x00, 0x01, 0x00, 0x00, 0x03, 0x77, 0x77, 0x77}),
					hotline.NewField(hotline.FieldNewsArtID, []byte{0x00, 0x00, 0x00, 0x00}),
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 0},
					Fields:    []hotline.Field{},
				},
			},
		},
		{
			name: "when PostArticle returns an error",
			args: args{
				cc: &hotline.ClientConn{
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("PostArticle", []string{"www"}, uint32(0), mock.AnythingOfType("hotline.NewsArtData")).Return(errors.New("write error"))
							return &m
						}(),
					},
					Logger: NewTestLogger(),
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsPostArt)
							return bits
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranPostNewsArt,
					[2]byte{0, 0},
					hotline.NewField(hotline.FieldNewsPath, []byte{0x00, 0x01, 0x00, 0x00, 0x03, 0x77, 0x77, 0x77}),
					hotline.NewField(hotline.FieldNewsArtID, []byte{0x00, 0x00, 0x00, 0x00}),
				),
			},
			wantRes: []hotline.Transaction{
				{
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte("Error posting news article.")),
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
		cc *hotline.ClientConn
		t  hotline.Transaction
	}
	tests := []struct {
		name    string
		args    args
		wantRes []hotline.Transaction
	}{
		{
			name: "when user does not have required permission",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							return bits
						}(),
					},
					Server: &hotline.Server{TextDecoder: charmap.Macintosh.NewDecoder(), TextEncoder: charmap.Macintosh.NewEncoder()},
				},
				t: hotline.NewTransaction(
					hotline.TranNewNewsCat, [2]byte{0, 1},
				),
			},
			wantRes: []hotline.Transaction{
				{
					Flags:     0x00,
					IsReply:   0x01,
					Type:      [2]byte{0, 0},
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedCreateNewsCategories)),
					},
				},
			},
		},
		{
			name: "when CreateGrouping returns an error",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsCreateCat)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     [2]byte{0, 1},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("CreateGrouping", []string{"test"}, "TestCat", hotline.NewsCategory).Return(errors.New("write error"))
							return &m
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranNewNewsCat, [2]byte{0, 1},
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
			wantRes: []hotline.Transaction{
				{
					ClientID:  [2]byte{0, 1},
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgCreateNewsCategory)),
					},
				},
			},
		},
		{
			name: "with a valid request",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsCreateCat)
							return bits
						}(),
					},
					Logger: NewTestLogger(),
					ID:     [2]byte{0, 1},
					Server: &hotline.Server{
						TextDecoder: charmap.Macintosh.NewDecoder(),
						TextEncoder: charmap.Macintosh.NewEncoder(),
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("CreateGrouping", []string{"test"}, "TestCat", hotline.NewsCategory).Return(nil)
							return &m
						}(),
					},
				},
				t: hotline.NewTransaction(
					hotline.TranNewNewsCat, [2]byte{0, 1},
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
			wantRes: []hotline.Transaction{
				{
					ClientID: [2]byte{0, 1},
					IsReply:  0x01,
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
		cc *hotline.ClientConn
		t  hotline.Transaction
	}
	tests := []struct {
		name string
		args args
		want []hotline.Transaction
	}{
		{
			name: "without news read access returns error",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{Access: hotline.AccessBitmap{}},
					ID:      [2]byte{0, 1},
				},
				t: hotline.NewTransaction(hotline.TranGetNewsCatNameList, [2]byte{0, 1}),
			},
			want: []hotline.Transaction{
				{
					ClientID:  [2]byte{0, 1},
					IsReply:   0x01,
					ErrorCode: [4]byte{0, 0, 0, 1},
					Fields: []hotline.Field{
						hotline.NewField(hotline.FieldError, []byte(ErrMsgNotAllowedReadNews)),
					},
				},
			},
		},
		{
			name: "with access returns news categories",
			args: args{
				cc: &hotline.ClientConn{
					Account: &hotline.Account{
						Access: func() hotline.AccessBitmap {
							var bits hotline.AccessBitmap
							bits.Set(hotline.AccessNewsReadArt)
							return bits
						}(),
					},
					ID:     [2]byte{0, 1},
					Logger: slog.New(slog.NewTextHandler(os.Stdout, nil)),
					Server: &hotline.Server{
						ThreadedNewsMgr: func() *hltest.MockThreadNewsMgr {
							m := hltest.MockThreadNewsMgr{}
							m.On("GetCategories", []string{}).Return([]hotline.NewsCategoryListData15{
								{
									Type: hotline.NewsBundle,
									Name: "Test Bundle",
								},
							})
							return &m
						}(),
					},
				},
				t: hotline.NewTransaction(hotline.TranGetNewsCatNameList, [2]byte{0, 1}),
			},
			want: []hotline.Transaction{
				{
					ClientID: [2]byte{0, 1},
					IsReply:  0x01,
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
	reader := &hotline.ClientConn{ID: [2]byte{0, 2}, Account: &hotline.Account{}}
	reader.Account.Access.Set(hotline.AccessNewsReadArt)
	nonReader := &hotline.ClientConn{ID: [2]byte{0, 3}, Account: &hotline.Account{}}

	clients := &hltest.MockClientMgr{}
	clients.On("List").Return([]*hotline.ClientConn{reader, nonReader})
	board := &mockReadWriteSeeker{}
	board.On("Write", mock.AnythingOfType("[]uint8")).Return(3, nil)

	poster := &hotline.ClientConn{
		ID:      [2]byte{0, 1},
		Account: &hotline.Account{},
		Server:  &hotline.Server{ClientMgr: clients, MessageBoard: board},
	}
	poster.Account.Access.Set(hotline.AccessNewsPostArt)

	tr := hotline.NewTransaction(hotline.TranOldPostNews, [2]byte{0, 1}, hotline.NewField(hotline.FieldData, []byte("hai")))
	res := HandleTranOldPostNews(poster, &tr)

	var notified []hotline.ClientID
	for _, r := range res {
		if r.Type == hotline.TranNewMsg {
			notified = append(notified, r.ClientID)
		}
	}
	assert.Equal(t, []hotline.ClientID{reader.ID}, notified)
	assert.Equal(t, uint8(1), res[len(res)-1].IsReply)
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
func newsHandlerConn(tn *ThreadedNewsYAML, userName string, access ...int) *hotline.ClientConn {
	var bits hotline.AccessBitmap
	for _, a := range access {
		bits.Set(a)
	}
	return &hotline.ClientConn{
		Account:  &hotline.Account{Access: bits},
		UserName: []byte(userName),
		Logger:   NewTestLogger(),
		Server:   &hotline.Server{ThreadedNewsMgr: tn},
	}
}

func errReplyText(t *testing.T, res []hotline.Transaction) string {
	t.Helper()
	require.Len(t, res, 1)
	require.Equal(t, [4]byte{0, 0, 0, 1}, res[0].ErrorCode)
	return string(res[0].GetField(hotline.FieldError).Data)
}

func TestHandlePostNewsArt_RefusesWithoutChangingNews(t *testing.T) {
	long := strings.Repeat("x", maxNewsStringBytes+1)
	tests := []struct {
		name    string
		path    []string
		title   string
		wantErr string
	}{
		{name: "category that does not exist", path: []string{"Missing"}, title: "junk", wantErr: ErrMsgPostNewsArticle},
		{name: "category in a bundle that does not exist", path: []string{"Archive", "Missing"}, title: "junk", wantErr: ErrMsgPostNewsArticle},
		{name: "bundle", path: []string{"Archive"}, title: "junk", wantErr: ErrMsgPostNewsArticle},
		{name: "title over 255 bytes", path: []string{"General"}, title: long, wantErr: ErrMsgNewsArticleTitleTooLong},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tn := newTestThreadedNews(t)
			before := readNewsFile(t, tn)
			cc := newsHandlerConn(tn, "guest", hotline.AccessNewsPostArt)

			tran := hotline.NewTransaction(hotline.TranPostNewsArt, [2]byte{0, 0},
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

	var res []hotline.Transaction
	for i := 0; i < 200; i++ {
		tran := hotline.NewTransaction(hotline.TranPostNewsArt, [2]byte{0, 0},
			hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath("General")),
			hotline.NewField(hotline.FieldNewsArtID, []byte{0, 0, 0, 0}),
			hotline.NewField(hotline.FieldNewsArtTitle, []byte(long)),
		)
		res = HandlePostNewsArt(cc, &tran)
		if res[0].ErrorCode != [4]byte{} {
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
		tran := hotline.NewTransaction(hotline.TranPostNewsArt, [2]byte{0, 0},
			hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath("Archive", "Old News")),
			hotline.NewField(hotline.FieldNewsArtID, []byte{0, 0, 0, parentID}),
			hotline.NewField(hotline.FieldNewsArtTitle, []byte(title)),
			hotline.NewField(hotline.FieldNewsArtData, []byte("body")),
		)
		res := HandlePostNewsArt(cc, &tran)
		require.Len(t, res, 1)
		require.Equal(t, [4]byte{}, res[0].ErrorCode)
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
	assert.Equal(t, 3, list.Count)
}

func TestHandleDelNewsArt_RefusesWithoutChangingNews(t *testing.T) {
	tests := []struct {
		name string
		path []string
		id   byte
	}{
		{name: "category that does not exist", path: []string{"Missing"}, id: 1},
		{name: "category in a bundle that does not exist", path: []string{"Archive", "Missing"}, id: 1},
		{name: "bundle", path: []string{"Archive"}, id: 1},
		{name: "article that does not exist", path: []string{"General"}, id: 99},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tn := newTestThreadedNews(t)
			before := readNewsFile(t, tn)
			cc := newsHandlerConn(tn, "admin", hotline.AccessNewsDeleteArt)

			tran := hotline.NewTransaction(hotline.TranDelNewsArt, [2]byte{0, 0},
				hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath(tt.path...)),
				hotline.NewField(hotline.FieldNewsArtID, []byte{0, 0, 0, tt.id}),
			)
			assert.Equal(t, ErrMsgDeleteNewsArticle, errReplyText(t, HandleDelNewsArt(cc, &tran)))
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
		handler hotline.HandlerFunc
		kind    hotline.TranType
		access  int
		field   hotline.FieldType
		wantErr string
	}{
		{"category under a missing parent", []string{"Missing"}, "New", HandleNewNewsCat, hotline.TranNewNewsCat, hotline.AccessNewsCreateCat, hotline.FieldNewsCatName, ErrMsgCreateNewsCategory},
		{"category inside a category", []string{"General"}, "New", HandleNewNewsCat, hotline.TranNewNewsCat, hotline.AccessNewsCreateCat, hotline.FieldNewsCatName, ErrMsgCreateNewsCategory},
		{"category name over 255 bytes", nil, strings.Repeat("n", 256), HandleNewNewsCat, hotline.TranNewNewsCat, hotline.AccessNewsCreateCat, hotline.FieldNewsCatName, ErrMsgCreateNewsCategory},
		{"folder under a missing parent", []string{"Missing", "Deeper"}, "New", HandleNewNewsFldr, hotline.TranNewNewsFldr, hotline.AccessNewsCreateFldr, hotline.FieldFileName, ErrMsgCreateNewsFolder},
		{"folder with an empty name", []string{"Archive"}, "", HandleNewNewsFldr, hotline.TranNewNewsFldr, hotline.AccessNewsCreateFldr, hotline.FieldFileName, ErrMsgCreateNewsFolder},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tn := newTestThreadedNews(t)
			before := readNewsFile(t, tn)
			cc := newsHandlerConn(tn, "admin", tt.access)

			tran := hotline.NewTransaction(tt.kind, [2]byte{0, 0},
				hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath(tt.path...)),
				hotline.NewField(tt.field, []byte(tt.item)),
			)
			assert.Equal(t, tt.wantErr, errReplyText(t, tt.handler(cc, &tran)))
			assert.Equal(t, before, readNewsFile(t, tn))
		})
	}
}

func TestHandleDelNewsItem_MissingItems(t *testing.T) {
	del := func(cc *hotline.ClientConn, path ...string) []hotline.Transaction {
		tran := hotline.NewTransaction(hotline.TranDelNewsItem, [2]byte{0, 0},
			hotline.NewField(hotline.FieldNewsPath, encodeTestNewsPath(path...)))
		return HandleDelNewsItem(cc, &tran)
	}

	t.Run("refused without rewriting the news file", func(t *testing.T) {
		for _, path := range [][]string{{"Missing"}, {"Missing", "Deeper"}, {"Archive", "Missing"}} {
			tn := newTestThreadedNews(t)
			before := readNewsFile(t, tn)
			cc := newsHandlerConn(tn, "admin", hotline.AccessNewsDeleteCat, hotline.AccessNewsDeleteFldr)
			assert.Equal(t, ErrMsgDeleteNewsItem, errReplyText(t, del(cc, path...)), "%v", path)
			assert.Equal(t, before, readNewsFile(t, tn))
		}
	})

	t.Run("a client without delete access is refused before the lookup", func(t *testing.T) {
		tn := newTestThreadedNews(t)
		cc := newsHandlerConn(tn, "guest")
		assert.Equal(t, ErrMsgNotAllowedDeleteNewsFolders, errReplyText(t, del(cc, "Missing")))
	})

	t.Run("an item saved without a type can still be deleted", func(t *testing.T) {
		tn := newTestThreadedNews(t)
		tn.ThreadedNews.Categories["Junk"] = hotline.NewsCategoryListData15{}
		cc := newsHandlerConn(tn, "admin", hotline.AccessNewsDeleteFldr)
		res := del(cc, "Junk")
		require.Len(t, res, 1)
		assert.Zero(t, res[0].ErrorCode)
		assert.Zero(t, tn.NewsItem([]string{"Junk"}))
	})
}
