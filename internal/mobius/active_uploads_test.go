package mobius

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// One upload runs to a path at a time, and none to a folder while one runs to something in it,
// or to something in a folder that is itself being uploaded.
func TestActiveUploadsRefuseASecondUpload(t *testing.T) {
	var uploads activeUploads
	folder := filepath.Join("/files", "Folder")
	file := filepath.Join(folder, "a.txt")

	end, ok := uploads.begin(file)
	require.True(t, ok)
	for _, path := range []string{file, folder, filepath.Join("/files", "Folder", ".", "a.txt")} {
		_, ok := uploads.begin(path)
		assert.False(t, ok, path)
	}
	other, ok := uploads.begin(filepath.Join(folder, "b.txt"))
	assert.True(t, ok, "another file of the folder")
	other()
	other, ok = uploads.begin(file + "2")
	assert.True(t, ok, "a name that only begins as the file's does")
	other()

	end()
	end, ok = uploads.begin(folder)
	require.True(t, ok, "the first upload has ended")
	_, ok = uploads.begin(file)
	assert.False(t, ok, "a file in a folder that is being uploaded")
	assert.True(t, uploads.active(file))
	end()
	assert.False(t, uploads.active(file))
}

// A folder upload saves into the folders below the one it names, so it holds those too, and a
// file upload holds the folders above it. Folders beside them are free.
func TestActiveUploadsHoldFoldersAboveAndBelow(t *testing.T) {
	var uploads activeUploads
	folder := filepath.Join("/files", "Folder")
	sub := filepath.Join(folder, "sub")

	end, ok := uploads.begin(folder)
	require.True(t, ok)
	assert.True(t, uploads.activeIn(folder))
	assert.True(t, uploads.activeIn(sub), "a folder in the one being uploaded")
	assert.True(t, uploads.activeIn(filepath.Join(sub, "deep")))
	assert.True(t, uploads.activeIn("/files"), "the folder above")
	assert.False(t, uploads.activeIn(folder+"2"), "a name that only begins as the folder's does")
	assert.False(t, uploads.activeIn(filepath.Join("/files", "Other")))
	end()
	assert.False(t, uploads.activeIn(sub))

	end, ok = uploads.begin(filepath.Join(sub, "a.txt"))
	require.True(t, ok)
	assert.True(t, uploads.activeIn(sub))
	assert.True(t, uploads.activeIn(folder))
	assert.False(t, uploads.activeIn(filepath.Join(folder, "beside")))
	end()
}
