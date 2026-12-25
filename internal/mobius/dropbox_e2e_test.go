package mobius

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A client that can rename and move files, but not view Drop Boxes, must not be able to reveal a
// Drop Box's contents by renaming the folder or moving files out, including through an alias.
func TestE2E_DropBoxChangesCannotExposeContents(t *testing.T) {
	s := startE2EServer(t)
	files := filepath.Join(s.cfgDir, "Files")
	box := filepath.Join(files, "Drop Box")
	secret := filepath.Join(box, "secret.txt")
	require.NoError(t, os.MkdirAll(box, 0755))
	require.NoError(t, os.WriteFile(secret, []byte("confidential upload"), 0644))
	// An alias to the Drop Box from an ordinary folder, as an administrator might make.
	require.NoError(t, os.MkdirAll(filepath.Join(files, "Shortcuts"), 0755))
	require.NoError(t, os.Symlink(box, filepath.Join(files, "Shortcuts", "box")))

	var access hotline.AccessBitmap
	for _, bit := range []hotline.Access{hotline.AccessDownloadFile, hotline.AccessRenameFolder, hotline.AccessRenameFile,
		hotline.AccessMoveFile, hotline.AccessMoveFolder, hotline.AccessNoAgreement} {
		access.Set(bit)
	}
	require.NoError(t, s.srv.AccountManager.Create(*NewAccount("organiser", "Organiser", string(hotline.Obfuscate([]byte("pw"))), access)))
	c := connectE2E(t, s.addr, "organiser", "pw")

	refused := func(t *testing.T, reply hotline.Transaction) {
		t.Helper()
		require.True(t, isError(reply))
		assert.Contains(t, []string{ErrMsgNotAllowedViewDropBoxes, ErrMsgNotAllowedRenameDropBoxes}, string(reply.Field(hotline.FieldError).Data))
	}

	t.Run("rename the Drop Box", func(t *testing.T) {
		refused(t, c.roundTrip(newReq(hotline.TranSetFileInfo,
			hotline.NewField(hotline.FieldFileName, []byte("Drop Box")),
			hotline.NewField(hotline.FieldFileNewName, []byte("Open")),
		)))
	})

	t.Run("move a file out", func(t *testing.T) {
		refused(t, c.roundTrip(newReq(hotline.TranMoveFile,
			hotline.NewField(hotline.FieldFilePath, encodeFilePath("Drop Box")),
			hotline.NewField(hotline.FieldFileName, []byte("secret.txt")),
			hotline.NewField(hotline.FieldFileNewPath, nil),
		)))
	})

	t.Run("move a file out through an alias", func(t *testing.T) {
		refused(t, c.roundTrip(newReq(hotline.TranMoveFile,
			hotline.NewField(hotline.FieldFilePath, encodeFilePath("Shortcuts/box")),
			hotline.NewField(hotline.FieldFileName, []byte("secret.txt")),
			hotline.NewField(hotline.FieldFileNewPath, nil),
		)))
	})

	t.Run("rename a file through an alias", func(t *testing.T) {
		refused(t, c.roundTrip(newReq(hotline.TranSetFileInfo,
			hotline.NewField(hotline.FieldFilePath, encodeFilePath("Shortcuts/box")),
			hotline.NewField(hotline.FieldFileName, []byte("secret.txt")),
			hotline.NewField(hotline.FieldFileNewName, []byte("public.txt")),
		)))
	})

	data, err := os.ReadFile(secret)
	require.NoError(t, err, "the upload is where it was")
	assert.Equal(t, "confidential upload", string(data))
	_, err = os.Stat(filepath.Join(files, "Open"))
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(files, "secret.txt"))
	assert.True(t, os.IsNotExist(err))

	t.Run("ordinary renames still work", func(t *testing.T) {
		reply := c.roundTrip(newReq(hotline.TranSetFileInfo,
			hotline.NewField(hotline.FieldFileName, []byte("Shortcuts")),
			hotline.NewField(hotline.FieldFileNewName, []byte("Links")),
		))
		require.False(t, isError(reply), string(reply.Field(hotline.FieldError).Data))
		_, err := os.Stat(filepath.Join(files, "Links"))
		assert.NoError(t, err)
	})
}
