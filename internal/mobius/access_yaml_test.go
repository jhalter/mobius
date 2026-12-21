package mobius

import (
	"strings"
	"testing"

	"github.com/jhalter/go-hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func Test_accessBitmap_UnmarshalYAML(t *testing.T) {
	// Test direct method call for explicit coverage
	t.Run("direct method call", func(t *testing.T) {
		var access yamlAccess
		err := access.UnmarshalYAML(func(v interface{}) error {
			switch ptr := v.(type) {
			case *interface{}:
				*ptr = map[string]interface{}{
					"DownloadFile": true,
					"UploadFile":   true,
				}
			}
			return nil
		})
		require.NoError(t, err)
		bits := hotline.AccessBitmap(access)
		assert.True(t, bits.IsSet(hotline.AccessDownloadFile))
		assert.True(t, bits.IsSet(hotline.AccessUploadFile))
	})

	// Original YAML unmarshaling tests
	tests := []struct {
		name     string
		yamlData string
		expected hotline.AccessBitmap
		wantErr  bool
	}{
		{
			name:     "unmarshal array format (legacy)",
			yamlData: "access: [96, 112, 12, 32, 3, 128, 0, 0]",
			expected: hotline.AccessBitmap{96, 112, 12, 32, 3, 128, 0, 0},
			wantErr:  false,
		},
		{
			name:     "legacy array with non-int element returns error",
			yamlData: `access: [96, "nope", 12, 32, 3, 128, 0, 0]`,
			wantErr:  true,
		},
		{
			name:     "legacy array with too many elements returns error",
			yamlData: "access: [1, 2, 3, 4, 5, 6, 7, 8, 9]",
			wantErr:  true,
		},
		{
			name: "unmarshal map format with true values",
			yamlData: `access:
  DownloadFile: true
  UploadFile: true
  DeleteFile: true`,
			expected: func() hotline.AccessBitmap {
				var bits hotline.AccessBitmap
				bits.Set(hotline.AccessDownloadFile)
				bits.Set(hotline.AccessUploadFile)
				bits.Set(hotline.AccessDeleteFile)
				return bits
			}(),
			wantErr: false,
		},
		{
			name: "unmarshal map format with false values",
			yamlData: `access:
  DownloadFile: false
  UploadFile: false
  DeleteFile: false`,
			expected: hotline.AccessBitmap{},
			wantErr:  false,
		},
		{
			name: "unmarshal map format with mixed values",
			yamlData: `access:
  DownloadFile: true
  UploadFile: false
  DeleteFile: true
  CreateFolder: true`,
			expected: func() hotline.AccessBitmap {
				var bits hotline.AccessBitmap
				bits.Set(hotline.AccessDownloadFile)
				bits.Set(hotline.AccessDeleteFile)
				bits.Set(hotline.AccessCreateFolder)
				return bits
			}(),
			wantErr: false,
		},
		{
			name: "unmarshal map format with all permissions",
			yamlData: `access:
  DeleteFile: true
  UploadFile: true
  DownloadFile: true
  RenameFile: true
  MoveFile: true
  CreateFolder: true
  DeleteFolder: true
  RenameFolder: true
  MoveFolder: true
  ReadChat: true
  SendChat: true
  OpenChat: true
  CloseChat: true
  ShowInList: true
  CreateUser: true
  DeleteUser: true
  OpenUser: true
  ModifyUser: true
  ChangeOwnPass: true
  NewsReadArt: true
  NewsPostArt: true
  DisconnectUser: true
  CannotBeDisconnected: true
  GetClientInfo: true
  UploadAnywhere: true
  AnyName: true
  NoAgreement: true
  SetFileComment: true
  SetFolderComment: true
  ViewDropBoxes: true
  MakeAlias: true
  Broadcast: true
  NewsDeleteArt: true
  NewsCreateCat: true
  NewsDeleteCat: true
  NewsCreateFldr: true
  NewsDeleteFldr: true
  SendPrivMsg: true
  UploadFolder: true
  DownloadFolder: true`,
			expected: func() hotline.AccessBitmap {
				var bits hotline.AccessBitmap
				bits.Set(hotline.AccessDeleteFile)
				bits.Set(hotline.AccessUploadFile)
				bits.Set(hotline.AccessDownloadFile)
				bits.Set(hotline.AccessRenameFile)
				bits.Set(hotline.AccessMoveFile)
				bits.Set(hotline.AccessCreateFolder)
				bits.Set(hotline.AccessDeleteFolder)
				bits.Set(hotline.AccessRenameFolder)
				bits.Set(hotline.AccessMoveFolder)
				bits.Set(hotline.AccessReadChat)
				bits.Set(hotline.AccessSendChat)
				bits.Set(hotline.AccessOpenChat)
				bits.Set(hotline.AccessCloseChat)
				bits.Set(hotline.AccessShowInList)
				bits.Set(hotline.AccessCreateUser)
				bits.Set(hotline.AccessDeleteUser)
				bits.Set(hotline.AccessOpenUser)
				bits.Set(hotline.AccessModifyUser)
				bits.Set(hotline.AccessChangeOwnPass)
				bits.Set(hotline.AccessNewsReadArt)
				bits.Set(hotline.AccessNewsPostArt)
				bits.Set(hotline.AccessDisconUser)
				bits.Set(hotline.AccessCannotBeDiscon)
				bits.Set(hotline.AccessGetClientInfo)
				bits.Set(hotline.AccessUploadAnywhere)
				bits.Set(hotline.AccessAnyName)
				bits.Set(hotline.AccessNoAgreement)
				bits.Set(hotline.AccessSetFileComment)
				bits.Set(hotline.AccessSetFolderComment)
				bits.Set(hotline.AccessViewDropBoxes)
				bits.Set(hotline.AccessMakeAlias)
				bits.Set(hotline.AccessBroadcast)
				bits.Set(hotline.AccessNewsDeleteArt)
				bits.Set(hotline.AccessNewsCreateCat)
				bits.Set(hotline.AccessNewsDeleteCat)
				bits.Set(hotline.AccessNewsCreateFldr)
				bits.Set(hotline.AccessNewsDeleteFldr)
				bits.Set(hotline.AccessSendPrivMsg)
				bits.Set(hotline.AccessUploadFolder)
				bits.Set(hotline.AccessDownloadFolder)
				return bits
			}(),
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var data struct {
				Access yamlAccess `yaml:"access"`
			}

			err := yaml.Unmarshal([]byte(tt.yamlData), &data)

			if tt.wantErr {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expected, hotline.AccessBitmap(data.Access))
		})
	}
}

func Test_accessBitmap_MarshalYAML(t *testing.T) {
	tests := []struct {
		name     string
		bits     hotline.AccessBitmap
		expected string
	}{
		{
			name: "empty access bitmap",
			bits: hotline.AccessBitmap{},
			expected: `    DownloadFile: false
    DownloadFolder: false
    UploadFile: false
    UploadFolder: false
    DeleteFile: false
    RenameFile: false
    MoveFile: false
    CreateFolder: false
    DeleteFolder: false
    RenameFolder: false
    MoveFolder: false
    ReadChat: false
    SendChat: false
    OpenChat: false
    CloseChat: false
    ShowInList: false
    CreateUser: false
    DeleteUser: false
    OpenUser: false
    ModifyUser: false
    ChangeOwnPass: false
    NewsReadArt: false
    NewsPostArt: false
    DisconnectUser: false
    CannotBeDisconnected: false
    GetClientInfo: false
    UploadAnywhere: false
    AnyName: false
    NoAgreement: false
    SetFileComment: false
    SetFolderComment: false
    ViewDropBoxes: false
    MakeAlias: false
    Broadcast: false
    NewsDeleteArt: false
    NewsCreateCat: false
    NewsDeleteCat: false
    NewsCreateFldr: false
    NewsDeleteFldr: false
    SendPrivMsg: false
`,
		},
		{
			name: "access bitmap with some permissions",
			bits: func() hotline.AccessBitmap {
				var bits hotline.AccessBitmap
				bits.Set(hotline.AccessDownloadFile)
				bits.Set(hotline.AccessUploadFile)
				bits.Set(hotline.AccessCreateFolder)
				bits.Set(hotline.AccessReadChat)
				return bits
			}(),
			expected: `    DownloadFile: true
    DownloadFolder: false
    UploadFile: true
    UploadFolder: false
    DeleteFile: false
    RenameFile: false
    MoveFile: false
    CreateFolder: true
    DeleteFolder: false
    RenameFolder: false
    MoveFolder: false
    ReadChat: true
    SendChat: false
    OpenChat: false
    CloseChat: false
    ShowInList: false
    CreateUser: false
    DeleteUser: false
    OpenUser: false
    ModifyUser: false
    ChangeOwnPass: false
    NewsReadArt: false
    NewsPostArt: false
    DisconnectUser: false
    CannotBeDisconnected: false
    GetClientInfo: false
    UploadAnywhere: false
    AnyName: false
    NoAgreement: false
    SetFileComment: false
    SetFolderComment: false
    ViewDropBoxes: false
    MakeAlias: false
    Broadcast: false
    NewsDeleteArt: false
    NewsCreateCat: false
    NewsDeleteCat: false
    NewsCreateFldr: false
    NewsDeleteFldr: false
    SendPrivMsg: false
`,
		},
		{
			name: "access bitmap with all permissions",
			bits: func() hotline.AccessBitmap {
				var bits hotline.AccessBitmap
				bits.Set(hotline.AccessDeleteFile)
				bits.Set(hotline.AccessUploadFile)
				bits.Set(hotline.AccessDownloadFile)
				bits.Set(hotline.AccessRenameFile)
				bits.Set(hotline.AccessMoveFile)
				bits.Set(hotline.AccessCreateFolder)
				bits.Set(hotline.AccessDeleteFolder)
				bits.Set(hotline.AccessRenameFolder)
				bits.Set(hotline.AccessMoveFolder)
				bits.Set(hotline.AccessReadChat)
				bits.Set(hotline.AccessSendChat)
				bits.Set(hotline.AccessOpenChat)
				bits.Set(hotline.AccessCloseChat)
				bits.Set(hotline.AccessShowInList)
				bits.Set(hotline.AccessCreateUser)
				bits.Set(hotline.AccessDeleteUser)
				bits.Set(hotline.AccessOpenUser)
				bits.Set(hotline.AccessModifyUser)
				bits.Set(hotline.AccessChangeOwnPass)
				bits.Set(hotline.AccessNewsReadArt)
				bits.Set(hotline.AccessNewsPostArt)
				bits.Set(hotline.AccessDisconUser)
				bits.Set(hotline.AccessCannotBeDiscon)
				bits.Set(hotline.AccessGetClientInfo)
				bits.Set(hotline.AccessUploadAnywhere)
				bits.Set(hotline.AccessAnyName)
				bits.Set(hotline.AccessNoAgreement)
				bits.Set(hotline.AccessSetFileComment)
				bits.Set(hotline.AccessSetFolderComment)
				bits.Set(hotline.AccessViewDropBoxes)
				bits.Set(hotline.AccessMakeAlias)
				bits.Set(hotline.AccessBroadcast)
				bits.Set(hotline.AccessNewsDeleteArt)
				bits.Set(hotline.AccessNewsCreateCat)
				bits.Set(hotline.AccessNewsDeleteCat)
				bits.Set(hotline.AccessNewsCreateFldr)
				bits.Set(hotline.AccessNewsDeleteFldr)
				bits.Set(hotline.AccessSendPrivMsg)
				bits.Set(hotline.AccessUploadFolder)
				bits.Set(hotline.AccessDownloadFolder)
				return bits
			}(),
			expected: `    DownloadFile: true
    DownloadFolder: true
    UploadFile: true
    UploadFolder: true
    DeleteFile: true
    RenameFile: true
    MoveFile: true
    CreateFolder: true
    DeleteFolder: true
    RenameFolder: true
    MoveFolder: true
    ReadChat: true
    SendChat: true
    OpenChat: true
    CloseChat: true
    ShowInList: true
    CreateUser: true
    DeleteUser: true
    OpenUser: true
    ModifyUser: true
    ChangeOwnPass: true
    NewsReadArt: true
    NewsPostArt: true
    DisconnectUser: true
    CannotBeDisconnected: true
    GetClientInfo: true
    UploadAnywhere: true
    AnyName: true
    NoAgreement: true
    SetFileComment: true
    SetFolderComment: true
    ViewDropBoxes: true
    MakeAlias: true
    Broadcast: true
    NewsDeleteArt: true
    NewsCreateCat: true
    NewsDeleteCat: true
    NewsCreateFldr: true
    NewsDeleteFldr: true
    SendPrivMsg: true
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Test via YAML marshaling
			yamlData, err := yaml.Marshal(struct {
				Access yamlAccess `yaml:"access"`
			}{Access: yamlAccess(tt.bits)})

			require.NoError(t, err)

			// Extract just the access portion
			lines := strings.Split(string(yamlData), "\n")
			var accessLines []string
			inAccess := false
			for _, line := range lines {
				if strings.HasPrefix(line, "access:") {
					inAccess = true
					continue
				}
				if inAccess && strings.HasPrefix(line, "    ") {
					accessLines = append(accessLines, line)
				}
			}

			actualAccess := strings.Join(accessLines, "\n") + "\n"
			assert.Equal(t, tt.expected, actualAccess)
		})
	}
}
