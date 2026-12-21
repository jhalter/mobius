package mobius

import (
	"testing"

	"github.com/jhalter/go-hotline"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
)

func Test_readPath(t *testing.T) {
	type args struct {
		fileRoot string
		filePath []byte
		fileName []byte
	}
	tests := []struct {
		name    string
		args    args
		want    string
		wantErr bool
	}{
		{
			name: "when filePath is invalid",
			args: args{
				fileRoot: "/usr/local/var/mobius/Files",
				filePath: []byte{
					0x61,
				},
				fileName: []byte{
					0x61, 0x61, 0x61,
				},
			},
			want:    "",
			wantErr: true,
		},
		{
			name: "when filePath is nil",
			args: args{
				fileRoot: "/usr/local/var/mobius/Files",
				filePath: nil,
				fileName: []byte("foo"),
			},
			want: "/usr/local/var/mobius/Files/foo",
		},
		{
			name: "when fileName contains .. are rejected",
			args: args{
				fileRoot: "/usr/local/var/mobius/Files",
				filePath: nil,
				fileName: []byte("../../../foo"),
			},
			want:    "",
			wantErr: true,
		},
		{
			name: "when filePath contains .. are rejected",
			args: args{
				fileRoot: "/usr/local/var/mobius/Files",
				filePath: []byte{
					0x00, 0x02,
					0x00, 0x00,
					0x03,
					0x2e, 0x2e, 0x2f,
					0x00, 0x00,
					0x08,
					0x41, 0x20, 0x53, 0x75, 0x62, 0x44, 0x69, 0x72,
				},
				fileName: []byte("foo"),
			},
			want:    "",
			wantErr: true,
		},
		{
			name: "when a filePath entry contains .. are rejected",
			args: args{
				fileRoot: "/usr/local/var/mobius/Files",
				filePath: []byte{
					0x00, 0x01,
					0x00, 0x00,
					0x0b,
					0x2e, 0x2e, 0x2f, 0x41, 0x20, 0x53, 0x75, 0x62, 0x44, 0x69, 0x72,
				},
				fileName: []byte("foo"),
			},
			want:    "",
			wantErr: true,
		},
		{
			name: "when filePath and fileName are nil",
			args: args{
				fileRoot: "/usr/local/var/mobius/Files",
				filePath: nil,
				fileName: nil,
			},
			want: "/usr/local/var/mobius/Files",
		},
		{
			name: "when fileRoot contains non-ASCII UTF-8 characters",
			args: args{
				fileRoot: "/files/español",
				filePath: nil,
				fileName: []byte("foo"),
			},
			want: "/files/español/foo",
		},
		{
			name: "when fileRoot contains non-ASCII and filePath has Mac Roman bytes",
			args: args{
				fileRoot: "/files/español",
				filePath: []byte{
					0x00, 0x01,
					0x00, 0x00,
					0x06,
					0x63, 0x61, 0x66, 0x8e, 0x73, 0x21, // "caf\x8es!" where 0x8e is Mac Roman é
				},
				fileName: []byte("foo"),
			},
			want: "/files/español/cafés!/foo",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReadPath(tt.args.fileRoot, tt.args.filePath, tt.args.fileName, charmap.Macintosh.NewDecoder())
			if (err != nil) != tt.wantErr {
				t.Errorf("ReadPath() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("ReadPath() got = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_readPath_NopDecoder(t *testing.T) {
	type args struct {
		fileRoot string
		filePath []byte
		fileName []byte
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "Mac Roman bytes pass through unchanged with Nop decoder",
			args: args{
				fileRoot: "/files",
				filePath: []byte{
					0x00, 0x01,
					0x00, 0x00,
					0x06,
					0x63, 0x61, 0x66, 0x8e, 0x73, 0x21, // "caf\x8es!" where 0x8e is Mac Roman é
				},
				fileName: []byte("foo"),
			},
			// With Nop decoder, 0x8e is NOT converted to UTF-8 é — it passes through as the raw byte.
			want: "/files/caf\x8es!/foo",
		},
		{
			name: "plain ASCII is unchanged with Nop decoder",
			args: args{
				fileRoot: "/files",
				filePath: nil,
				fileName: []byte("hello.txt"),
			},
			want: "/files/hello.txt",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReadPath(tt.args.fileRoot, tt.args.filePath, tt.args.fileName, encoding.Nop.NewDecoder())
			if err != nil {
				t.Errorf("ReadPath() error = %v", err)
				return
			}
			if got != tt.want {
				t.Errorf("ReadPath() got = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestIsUploadDir(t *testing.T) {
	for _, tc := range []struct {
		path []string
		want bool
	}{
		{nil, false},
		{[]string{"Uploads"}, true},
		{[]string{"files", "My UPLOAD folder"}, true},
		{[]string{"Uploads", "inner"}, false},
		{[]string{"Downloads"}, false},
	} {
		fp := hotline.NewFilePath(tc.path...)
		if got := IsUploadDir(&fp); got != tc.want {
			t.Errorf("IsUploadDir(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}
