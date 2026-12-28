package mobius

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withoutDropBoxes returns a client with every right but View Drop Boxes, whose reads go through
// the Drop Box rules.
func withoutDropBoxes(t *testing.T) *ClientConn {
	t.Helper()
	cc := fieldValidationClient(t)
	cc.Account.Access = hotline.AccessBitmap{}
	for i := hotline.Access(0); i < 64; i++ {
		if i != hotline.AccessViewDropBoxes {
			cc.Account.Access.Set(i)
		}
	}
	return cc
}

// answered returns the replies of handle, which must not wait on a lock it holds itself.
func answered(t *testing.T, handle func() []Transaction) []Transaction {
	t.Helper()
	done := make(chan []Transaction, 1)
	go func() { done <- handle() }()
	select {
	case res := <-done:
		return res
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the request never returned")
		return nil
	}
}

// A request that looks at an alias while it keeps items from moving does so for a client whose
// reads follow the Drop Box rules too, and leaves the library open to the next request.
func TestAliasRequestsWithoutViewDropBoxes(t *testing.T) {
	t.Run("a comment on an alias", func(t *testing.T) {
		cc := withoutDropBoxes(t)
		root := cc.FileRoot()
		require.NoError(t, os.WriteFile(filepath.Join(root, "orig.zip"), []byte("0123456789"), 0o644))
		require.NoError(t, os.Mkdir(filepath.Join(root, "New"), 0o755))
		into := hotline.NewField(hotline.FieldFileNewPath, encodeFilePath("New"))
		one(t, HandleMakeAlias(cc, fileReq(cc, hotline.TranMakeFileAlias, "", "orig.zip", into)))

		comment := hotline.NewField(hotline.FieldFileComment, []byte("shared"))
		one(t, answered(t, func() []Transaction {
			return HandleSetFileInfo(cc, fileReq(cc, hotline.TranSetFileInfo, "New", "orig.zip", comment))
		}))

		original := one(t, answered(t, func() []Transaction {
			return HandleGetFileInfo(cc, fileReq(cc, hotline.TranGetFileInfo, "", "orig.zip"))
		}))
		assert.Equal(t, "shared", string(original.Field(hotline.FieldFileComment).Data))
	})

	t.Run("the deletion of a dead alias", func(t *testing.T) {
		cc := withoutDropBoxes(t)
		root := cc.FileRoot()
		require.NoError(t, os.Symlink(filepath.Join(root, "gone"), filepath.Join(root, "dead")))

		one(t, answered(t, func() []Transaction {
			return HandleDeleteFile(cc, fileReq(cc, hotline.TranDeleteFile, "", "dead"))
		}))
		_, err := os.Lstat(filepath.Join(root, "dead"))
		assert.ErrorIs(t, err, os.ErrNotExist)

		one(t, answered(t, func() []Transaction {
			return HandleGetFileNameList(cc, fileReq(cc, hotline.TranGetFileNameList, "", ""))
		}))
	})
}
