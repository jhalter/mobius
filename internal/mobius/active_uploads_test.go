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
