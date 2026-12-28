package mobius

import (
	"cmp"
	"encoding/binary"
	"io"
	"log/slog"
	"os"
	"slices"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// mockMessageBoard is a MessageBoard whose answers a test sets.
type mockMessageBoard struct {
	mock.Mock
}

func (m *mockMessageBoard) Bytes() []byte {
	board, _ := m.Called().Get(0).([]byte)
	return board
}

func (m *mockMessageBoard) Post(post []byte) error {
	return m.Called(post).Error(0)
}

type nopReadWriteCloser struct{}

func (nopReadWriteCloser) Read([]byte) (int, error) { return 0, io.EOF }

func (nopReadWriteCloser) Write(p []byte) (int, error) { return len(p), nil }

func (nopReadWriteCloser) Close() error { return nil }

func NewTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stdout, nil))
}

var tranSortFunc = func(a, b Transaction) int {
	return cmp.Compare(
		binary.BigEndian.Uint16(a.ClientID.Bytes()),
		binary.BigEndian.Uint16(b.ClientID.Bytes()),
	)
}

// TranAssertEqual compares equality of transactions slices after stripping out the random transaction Type
func TranAssertEqual(t *testing.T, tran1, tran2 []Transaction) bool {
	var newT1 []Transaction
	var newT2 []Transaction

	for _, trans := range tran1 {
		trans.ID = 0
		var fs []hotline.Field
		for _, field := range trans.Fields {
			if field.Type == hotline.FieldRefNum { // FieldRefNum
				continue
			}
			if field.Type == hotline.FieldChatID { // FieldChatID
				continue
			}

			fs = append(fs, field)
		}
		trans.Fields = fs
		newT1 = append(newT1, trans)
	}

	for _, trans := range tran2 {
		trans.ID = 0
		var fs []hotline.Field
		for _, field := range trans.Fields {
			if field.Type == hotline.FieldRefNum { // FieldRefNum
				continue
			}
			if field.Type == hotline.FieldChatID { // FieldChatID
				continue
			}

			fs = append(fs, field)
		}
		trans.Fields = fs
		newT2 = append(newT2, trans)
	}

	slices.SortFunc(newT1, tranSortFunc)
	slices.SortFunc(newT2, tranSortFunc)

	return assert.Equal(t, newT1, newT2)
}

// tempStore returns a store that serves everything under the system's temporary folder, where
// tests keep their files, and under the folder of this package, which holds the fixtures.
func tempStore() *OSFileStore {
	return NewOSFileStore(os.TempDir(), ".")
}
