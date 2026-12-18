package hotline

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReadUser(t *testing.T) {
	type args struct {
		b []byte
	}
	tests := []struct {
		name    string
		args    args
		want    *User
		wantErr bool
	}{
		{
			name: "returns expected User struct",
			args: args{
				b: []byte{
					0x00, 0x01,
					0x07, 0xd0,
					0x00, 0x01,
					0x00, 0x03,
					0x61, 0x61, 0x61,
				},
			},
			want: &User{
				ID: [2]byte{
					0x00, 0x01,
				},
				Icon: []byte{
					0x07, 0xd0,
				},
				Flags: []byte{
					0x00, 0x01,
				},
				Name: "aaa",
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var user User
			_, err := user.Write(tt.args.b)
			if (err != nil) != tt.wantErr {
				t.Errorf("ReadUser() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !assert.Equal(t, tt.want, &user) {
				t.Errorf("ReadUser() got = %v, want %v", user, tt.want)
			}
		})
	}
}

func TestNegatedUserString(t *testing.T) {
	type args struct {
		encodedString []byte
	}
	tests := []struct {
		name string
		args args
		want []byte
	}{
		{
			name: "encodes bytes to expected string",
			args: args{
				encodedString: []byte("guest"),
			},
			want: []byte{0x98, 0x8a, 0x9a, 0x8c, 0x8b},
		},
		{
			name: "encodes bytes with numerals to expected string",
			args: args{
				encodedString: []byte("foo1"),
			},
			want: []byte{0x99, 0x90, 0x90, 0xce},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EncodeString(tt.args.encodedString); !bytes.Equal(got, tt.want) {
				t.Errorf("NegatedUserString() = %x, want %x", got, tt.want)
			}
		})
	}
}

// A user list entry always encodes the icon and flags in 2 bytes each.
func TestUserReadFixesIconAndFlagsWidth(t *testing.T) {
	for _, icon := range [][]byte{nil, {1}, {0, 0, 0, 9}, {0, 0x80, 0, 2, 0, 5, 'A', 'd', 'm', 'i', 'n'}} {
		u := User{ID: [2]byte{0, 1}, Icon: icon, Flags: []byte{0, 0}, Name: "bob"}
		b, err := io.ReadAll(&u)
		assert.NoError(t, err)
		assert.Len(t, b, 8+len("bob"), "icon %v", icon)
		assert.Equal(t, "bob", string(b[8:]))
	}
}
