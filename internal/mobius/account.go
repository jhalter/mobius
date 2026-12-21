package mobius

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/jhalter/go-hotline"
	"golang.org/x/crypto/bcrypt"
)

type Account struct {
	Login    string               `yaml:"Login"`
	Name     string               `yaml:"Name"`
	Password string               `yaml:"Password"`
	Access   hotline.AccessBitmap `yaml:"Access"`
	FileRoot string               `yaml:"FileRoot"`

	readOffset int // Internal offset to track read progress
}

// accountYAML is the layout of an account file.
type accountYAML struct {
	Login    string     `yaml:"Login"`
	Name     string     `yaml:"Name"`
	Password string     `yaml:"Password"`
	Access   yamlAccess `yaml:"Access"`
	FileRoot string     `yaml:"FileRoot"`
}

// MarshalYAML writes the account in the account file layout, with access as named flags.
func (a Account) MarshalYAML() (any, error) {
	return accountYAML{
		Login:    a.Login,
		Name:     a.Name,
		Password: a.Password,
		Access:   yamlAccess(a.Access),
		FileRoot: a.FileRoot,
	}, nil
}

// UnmarshalYAML reads an account file, accepting either access format.
func (a *Account) UnmarshalYAML(unmarshal func(any) error) error {
	var f accountYAML
	if err := unmarshal(&f); err != nil {
		return err
	}
	*a = Account{
		Login:    f.Login,
		Name:     f.Name,
		Password: f.Password,
		Access:   hotline.AccessBitmap(f.Access),
		FileRoot: f.FileRoot,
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
	fields := []hotline.Field{
		hotline.NewField(hotline.FieldUserName, []byte(a.Name)),
		hotline.NewField(hotline.FieldUserLogin, hotline.EncodeString([]byte(a.Login))),
		hotline.NewField(hotline.FieldUserAccess, a.Access[:]),
	}

	if a.HasPassword() {
		fields = append(fields, hotline.NewField(hotline.FieldUserPassword, []byte("x")))
	}

	fieldCount := make([]byte, 2)
	binary.BigEndian.PutUint16(fieldCount, uint16(len(fields)))

	var fieldBytes []byte
	for _, field := range fields {
		b, err := field.MarshalBinary()
		if err != nil {
			return 0, fmt.Errorf("error reading field: %w", err)
		}
		fieldBytes = append(fieldBytes, b...)
	}

	buf := slices.Concat(fieldCount, fieldBytes)
	return readFrom(p, &a.readOffset, buf)
}

// HashAndSalt generates a password hash from a users obfuscated plaintext password
func HashAndSalt(pwd []byte) string {
	hash, _ := bcrypt.GenerateFromPassword(pwd, bcrypt.MinCost)

	return string(hash)
}
