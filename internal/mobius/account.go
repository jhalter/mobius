package mobius

import (
	"fmt"

	"github.com/jhalter/hotline"
	"golang.org/x/crypto/bcrypt"
)

type Account struct {
	Login            string               `yaml:"Login"`
	Name             string               `yaml:"Name"`
	Password         string               `yaml:"Password"`
	Access           hotline.AccessBitmap `yaml:"Access"`
	FileRoot         string               `yaml:"FileRoot"`
	HideFromUserList bool                 `yaml:"HideFromUserList,omitempty"`

	readOffset int // Internal offset to track read progress
}

// accountYAML is the layout of an account file.
type accountYAML struct {
	Login            string     `yaml:"Login"`
	Name             yamlText   `yaml:"Name"`
	Password         string     `yaml:"Password"`
	Access           yamlAccess `yaml:"Access"`
	FileRoot         string     `yaml:"FileRoot"`
	HideFromUserList bool       `yaml:"HideFromUserList,omitempty"`
}

// MarshalYAML writes the account in the account file layout, with access as named flags.
func (a Account) MarshalYAML() (any, error) {
	return accountYAML{
		Login:            a.Login,
		Name:             yamlText(a.Name),
		Password:         a.Password,
		Access:           yamlAccess(a.Access),
		FileRoot:         a.FileRoot,
		HideFromUserList: a.HideFromUserList,
	}, nil
}

// UnmarshalYAML reads an account file, accepting either access format.
func (a *Account) UnmarshalYAML(unmarshal func(any) error) error {
	var f accountYAML
	if err := unmarshal(&f); err != nil {
		return err
	}
	*a = Account{
		Login:            f.Login,
		Name:             string(f.Name),
		Password:         f.Password,
		Access:           hotline.AccessBitmap(f.Access),
		FileRoot:         f.FileRoot,
		HideFromUserList: f.HideFromUserList,
	}
	return nil
}

func NewAccount(login, name, password string, access hotline.AccessBitmap) *Account {
	return &Account{
		Login:    login,
		Name:     name,
		Password: HashAndSalt([]byte(password)),
		Access:   access,
	}
}

// HasPassword reports whether the account has a non-empty password.
func (a *Account) HasPassword() bool {
	return bcrypt.CompareHashAndPassword([]byte(a.Password), []byte("")) != nil
}

// Read implements io.Reader interface for Account
func (a *Account) Read(p []byte) (int, error) {
	var fields []hotline.Field
	if a.Name != "" { // the original servers leave an empty name out
		fields = append(fields, hotline.NewField(hotline.FieldUserName, []byte(a.Name)))
	}
	fields = append(fields,
		hotline.NewField(hotline.FieldUserLogin, hotline.Obfuscate([]byte(a.Login))),
		hotline.NewField(hotline.FieldUserAccess, a.Access[:]),
	)

	if a.HasPassword() {
		fields = append(fields, hotline.NewField(hotline.FieldUserPassword, []byte("x")))
	}

	buf, err := hotline.MarshalFields(fields)
	if err != nil {
		return 0, fmt.Errorf("encode account: %w", err)
	}
	return readFrom(p, &a.readOffset, buf)
}

// maxPasswordLen is how many bytes of a password count, as on Hotline Server 1.9.1: what a client
// sends beyond them is cut off, when an account is saved and when a client logs in.
const maxPasswordLen = 31

// cutPassword returns the bytes of pwd that count.
func cutPassword(pwd []byte) []byte {
	return pwd[:min(len(pwd), maxPasswordLen)]
}

// HashAndSalt generates a password hash from a users obfuscated plaintext password, of which the
// first maxPasswordLen bytes count.
func HashAndSalt(pwd []byte) string {
	hash, _ := bcrypt.GenerateFromPassword(cutPassword(pwd), bcrypt.MinCost)

	return string(hash)
}
