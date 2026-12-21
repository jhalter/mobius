package mobius

import (
	"fmt"

	"github.com/jhalter/go-hotline"
)

// yamlAccess stores an account's access bitmap in its YAML file as named boolean flags. It also
// reads the array of byte values that Mobius versions before v0.17.0 wrote.
type yamlAccess hotline.AccessBitmap

func (bits *yamlAccess) UnmarshalYAML(unmarshal func(interface{}) error) error {
	var flags interface{}
	err := unmarshal(&flags)
	if err != nil {
		return fmt.Errorf("unmarshal access bitmap: %w", err)
	}

	switch v := flags.(type) {
	case []interface{}:
		// Mobius versions < v0.17.0 store the user access bitmap as an array of int values like:
		// [96, 112, 12, 32, 3, 128, 0, 0]
		// This case supports reading of user config files using this format.
		for i, elem := range v {
			if i >= len(bits) {
				return fmt.Errorf("unmarshal access bitmap: too many elements (%d, max %d)", len(v), len(bits))
			}
			n, ok := elem.(int)
			if !ok {
				return fmt.Errorf("unmarshal access bitmap: element %d is %T, want int", i, elem)
			}
			bits[i] = byte(n)
		}
	case map[string]interface{}:
		// Mobius versions >= v0.17.0 store the user access bitmap as map[string]bool to provide a human-readable view of
		// the account permissions.
		accessMap := map[string]hotline.Access{
			"DeleteFile":           hotline.AccessDeleteFile,
			"UploadFile":           hotline.AccessUploadFile,
			"DownloadFile":         hotline.AccessDownloadFile,
			"RenameFile":           hotline.AccessRenameFile,
			"MoveFile":             hotline.AccessMoveFile,
			"CreateFolder":         hotline.AccessCreateFolder,
			"DeleteFolder":         hotline.AccessDeleteFolder,
			"RenameFolder":         hotline.AccessRenameFolder,
			"MoveFolder":           hotline.AccessMoveFolder,
			"ReadChat":             hotline.AccessReadChat,
			"SendChat":             hotline.AccessSendChat,
			"OpenChat":             hotline.AccessOpenChat,
			"CloseChat":            hotline.AccessCloseChat,
			"ShowInList":           hotline.AccessShowInList,
			"CreateUser":           hotline.AccessCreateUser,
			"DeleteUser":           hotline.AccessDeleteUser,
			"OpenUser":             hotline.AccessOpenUser,
			"ModifyUser":           hotline.AccessModifyUser,
			"ChangeOwnPass":        hotline.AccessChangeOwnPass,
			"NewsReadArt":          hotline.AccessNewsReadArt,
			"NewsPostArt":          hotline.AccessNewsPostArt,
			"DisconnectUser":       hotline.AccessDisconUser,
			"CannotBeDisconnected": hotline.AccessCannotBeDiscon,
			"GetClientInfo":        hotline.AccessGetClientInfo,
			"UploadAnywhere":       hotline.AccessUploadAnywhere,
			"AnyName":              hotline.AccessAnyName,
			"NoAgreement":          hotline.AccessNoAgreement,
			"SetFileComment":       hotline.AccessSetFileComment,
			"SetFolderComment":     hotline.AccessSetFolderComment,
			"ViewDropBoxes":        hotline.AccessViewDropBoxes,
			"MakeAlias":            hotline.AccessMakeAlias,
			"Broadcast":            hotline.AccessBroadcast,
			"NewsDeleteArt":        hotline.AccessNewsDeleteArt,
			"NewsCreateCat":        hotline.AccessNewsCreateCat,
			"NewsDeleteCat":        hotline.AccessNewsDeleteCat,
			"NewsCreateFldr":       hotline.AccessNewsCreateFldr,
			"NewsDeleteFldr":       hotline.AccessNewsDeleteFldr,
			"SendPrivMsg":          hotline.AccessSendPrivMsg,
			"UploadFolder":         hotline.AccessUploadFolder,
			"DownloadFolder":       hotline.AccessDownloadFolder,
		}

		for key, accessBit := range accessMap {
			if flag, ok := v[key].(bool); ok && flag {
				(*hotline.AccessBitmap)(bits).Set(accessBit)
			}
		}
	}

	return nil
}

// accessFlags is used to render the access bitmap to human-readable boolean flags in the account yaml.
type accessFlags struct {
	DownloadFile         bool `yaml:"DownloadFile"`
	DownloadFolder       bool `yaml:"DownloadFolder"`
	UploadFile           bool `yaml:"UploadFile"`
	UploadFolder         bool `yaml:"UploadFolder"`
	DeleteFile           bool `yaml:"DeleteFile"`
	RenameFile           bool `yaml:"RenameFile"`
	MoveFile             bool `yaml:"MoveFile"`
	CreateFolder         bool `yaml:"CreateFolder"`
	DeleteFolder         bool `yaml:"DeleteFolder"`
	RenameFolder         bool `yaml:"RenameFolder"`
	MoveFolder           bool `yaml:"MoveFolder"`
	ReadChat             bool `yaml:"ReadChat"`
	SendChat             bool `yaml:"SendChat"`
	OpenChat             bool `yaml:"OpenChat"`
	CloseChat            bool `yaml:"CloseChat"`
	ShowInList           bool `yaml:"ShowInList"`
	CreateUser           bool `yaml:"CreateUser"`
	DeleteUser           bool `yaml:"DeleteUser"`
	OpenUser             bool `yaml:"OpenUser"`
	ModifyUser           bool `yaml:"ModifyUser"`
	ChangeOwnPass        bool `yaml:"ChangeOwnPass"`
	NewsReadArt          bool `yaml:"NewsReadArt"`
	NewsPostArt          bool `yaml:"NewsPostArt"`
	DisconnectUser       bool `yaml:"DisconnectUser"`
	CannotBeDisconnected bool `yaml:"CannotBeDisconnected"`
	GetClientInfo        bool `yaml:"GetClientInfo"`
	UploadAnywhere       bool `yaml:"UploadAnywhere"`
	AnyName              bool `yaml:"AnyName"`
	NoAgreement          bool `yaml:"NoAgreement"`
	SetFileComment       bool `yaml:"SetFileComment"`
	SetFolderComment     bool `yaml:"SetFolderComment"`
	ViewDropBoxes        bool `yaml:"ViewDropBoxes"`
	MakeAlias            bool `yaml:"MakeAlias"`
	Broadcast            bool `yaml:"Broadcast"`
	NewsDeleteArt        bool `yaml:"NewsDeleteArt"`
	NewsCreateCat        bool `yaml:"NewsCreateCat"`
	NewsDeleteCat        bool `yaml:"NewsDeleteCat"`
	NewsCreateFldr       bool `yaml:"NewsCreateFldr"`
	NewsDeleteFldr       bool `yaml:"NewsDeleteFldr"`
	SendPrivMsg          bool `yaml:"SendPrivMsg"`
}

func (bits yamlAccess) MarshalYAML() (interface{}, error) {
	return accessFlags{
		DownloadFile:         (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessDownloadFile),
		DownloadFolder:       (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessDownloadFolder),
		UploadFolder:         (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessUploadFolder),
		DeleteFile:           (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessDeleteFile),
		UploadFile:           (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessUploadFile),
		RenameFile:           (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessRenameFile),
		MoveFile:             (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessMoveFile),
		CreateFolder:         (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessCreateFolder),
		DeleteFolder:         (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessDeleteFolder),
		RenameFolder:         (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessRenameFolder),
		MoveFolder:           (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessMoveFolder),
		ReadChat:             (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessReadChat),
		SendChat:             (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessSendChat),
		OpenChat:             (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessOpenChat),
		CloseChat:            (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessCloseChat),
		ShowInList:           (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessShowInList),
		CreateUser:           (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessCreateUser),
		DeleteUser:           (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessDeleteUser),
		OpenUser:             (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessOpenUser),
		ModifyUser:           (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessModifyUser),
		ChangeOwnPass:        (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessChangeOwnPass),
		NewsReadArt:          (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessNewsReadArt),
		NewsPostArt:          (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessNewsPostArt),
		DisconnectUser:       (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessDisconUser),
		CannotBeDisconnected: (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessCannotBeDiscon),
		GetClientInfo:        (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessGetClientInfo),
		UploadAnywhere:       (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessUploadAnywhere),
		AnyName:              (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessAnyName),
		NoAgreement:          (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessNoAgreement),
		SetFileComment:       (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessSetFileComment),
		SetFolderComment:     (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessSetFolderComment),
		ViewDropBoxes:        (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessViewDropBoxes),
		MakeAlias:            (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessMakeAlias),
		Broadcast:            (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessBroadcast),
		NewsDeleteArt:        (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessNewsDeleteArt),
		NewsCreateCat:        (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessNewsCreateCat),
		NewsDeleteCat:        (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessNewsDeleteCat),
		NewsCreateFldr:       (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessNewsCreateFldr),
		NewsDeleteFldr:       (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessNewsDeleteFldr),
		SendPrivMsg:          (*hotline.AccessBitmap)(&bits).IsSet(hotline.AccessSendPrivMsg),
	}, nil
}
