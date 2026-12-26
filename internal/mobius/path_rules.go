package mobius

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/jhalter/hotline"
	"golang.org/x/text/encoding"
	"golang.org/x/text/unicode/norm"
)

// ErrInvalidPath indicates a client file name or path item that does not name exactly one
// entry inside its parent folder.
var ErrInvalidPath = errors.New("invalid file path")

// validLocalName reports whether name names exactly one entry inside its parent folder on the
// operating system goos. Names are rejected rather than cleaned: cleaning "upload/.." yields a
// different folder from the one the client named, which permission checks on the raw item would not
// see.
func validLocalName(goos, name string) bool {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return false
	}
	// Windows also separates folders by backslashes, uses colons for drives and alternate data
	// streams, and ignores dots and spaces at the end of a name.
	return goos != "windows" || !strings.ContainsAny(name, `\:`) && strings.TrimRight(name, " .") != ""
}

// leavesFolder reports whether some program could read name as a path that leads out of the folder
// it is in: one that starts at the root, or has ".." in it, with any system's separators. Windows
// ignores spaces and dots at the end of a name, and older versions took "..." for two folders up.
// A name that would be a path to a hidden file, such as "x/.ssh", counts too.
func leavesFolder(name string) bool {
	name = strings.TrimFunc(name, isBlank)
	parts := strings.FieldsFunc(name, func(r rune) bool { return strings.ContainsRune(`/\:`, r) })
	return strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) ||
		slices.ContainsFunc(parts, func(part string) bool {
			part = strings.TrimFunc(part, isBlank)
			onlyDots := strings.TrimFunc(part, func(r rune) bool { return r == '.' || isBlank(r) }) == ""
			return strings.HasPrefix(part, ".") && (part != name || onlyDots)
		})
}

// isBlank reports whether r may show as nothing, or is a byte that is not valid UTF-8, which may be
// a space in another encoding.
func isBlank(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r) || r == unicode.ReplacementChar
}

// foldName returns name with every difference removed that some filesystem ignores when it looks
// up a name: letter case on macOS and Windows, invisible characters on HFS+ and on ext4 with case
// folding, and the different forms of a character, such as full-width letters, on ZFS with
// normalization. No filesystem ignores all of them, so two names that fold alike may be two
// folders. A rule that protects a name therefore protects more than it has to, never less.
func foldName(name string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
			return -1
		}
		return r
	}, norm.NFKD.String(name)))
}

// isCompanion reports whether name is one that Mobius gives the hidden files beside a file that
// hold its resource fork and information fork.
func isCompanion(name string) bool {
	name = foldName(name)
	return strings.HasPrefix(name, infoForkNamePrefix) || strings.HasPrefix(name, rsrcForkNamePrefix)
}

// Names on a classic Mac can contain slashes and backslashes, but not colons.
var (
	localNames  = newLocalNameReplacer(runtime.GOOS)
	clientNames = newClientNameReplacer(runtime.GOOS)
)

// toClientName returns the name for clients of the file or folder called name on disk. It never
// returns a path out of the folder that a client saves the file in: a name on disk that would be
// one, which clients cannot give a file, is defused.
func toClientName(name string) string {
	converted := clientNames.Replace(name)
	if converted == "" || leavesFolder(converted) {
		return "_" + unsafeNameParts.Replace(converted)
	}
	return converted
}

var unsafeNameParts = strings.NewReplacer("/", "_", `\`, "_", ":", "_")

// newLocalNameReplacer returns the replacer that turns a client's name for a file into its name on
// disk. A slash becomes a colon, as on macOS, whose Finder shows it as a slash again. Windows can
// use none of these characters.
func newLocalNameReplacer(goos string) *strings.Replacer {
	if goos == "windows" {
		return strings.NewReplacer("/", "_", `\`, "_", ":", "_")
	}
	return strings.NewReplacer("/", ":")
}

// newClientNameReplacer returns the replacer that turns a name on disk into the one for clients.
func newClientNameReplacer(goos string) *strings.Replacer {
	if goos == "windows" {
		// Only an object store filled from another system can have such names.
		return strings.NewReplacer("/", "_", `\`, "_", ":", "_")
	}
	return strings.NewReplacer(":", "/")
}

// decodeName returns the name on disk for a name from a client, which must name one entry inside
// its parent folder.
//
// A name that looks like a path out of that folder would be harmless on disk, but is refused all
// the same: other clients that it is listed to might follow it. The name of a companion file is
// refused because it would change the details of another file, and a name that ends as a partial
// upload's does because it would be listed as another file's name.
func decodeName(decoder *encoding.Decoder, name []byte) (string, error) {
	decoded, err := decoder.String(string(name))
	if err != nil {
		return "", fmt.Errorf("invalid name encoding: %w", err)
	}
	local := localNames.Replace(decoded)
	// File lists show a partial file without its suffix, so what remains must be safe too.
	listed := strings.TrimSuffix(decoded, IncompleteFileSuffix)
	if leavesFolder(decoded) || leavesFolder(listed) || !validLocalName(runtime.GOOS, local) || !filepath.IsLocal(local) {
		return "", fmt.Errorf("%w: name %q", ErrInvalidPath, decoded)
	}
	if isCompanion(local) || endsAsPartial(decoded) {
		// The suffix of a partial upload is the server's own too: file lists leave it out, so a
		// finished "a.incomplete" would be listed as a second "a" that no client could reach.
		return "", fmt.Errorf("%w: name %q is reserved", ErrInvalidPath, decoded)
	}
	return local, nil
}

// joinNames joins names from decodeName into a relative path. Each is a single name, so the path
// cannot lead out of the folder that it is relative to. This checks that again on the result, in
// case a name ever gets here unchecked.
func joinNames(names ...string) (string, error) {
	joined := path.Join(names...)
	if joined != "" && !filepath.IsLocal(joined) {
		return "", fmt.Errorf("%w: %q", ErrInvalidPath, joined)
	}
	return joined, nil
}

// ReadPath returns the path of fileName within filePath under fileRoot. Every path item and a
// non-empty fileName must each be a single path component; an empty fileName refers to the
// folder named by filePath.
func ReadPath(fileRoot string, filePath, fileName []byte, decoder *encoding.Decoder) (fullPath string, err error) {
	var fp hotline.FilePath
	if filePath != nil {
		if err = fp.UnmarshalBinary(filePath); err != nil {
			return "", err
		}
	}

	// Decode only client-provided path components. The fileRoot is already a UTF-8 filesystem path
	// and must not be decoded.
	var names []string
	for _, pathItem := range fp {
		name, err := decodeName(decoder, []byte(pathItem))
		if err != nil {
			return "", fmt.Errorf("path item: %w", err)
		}
		names = append(names, name)
	}

	if len(fileName) > 0 {
		name, err := decodeName(decoder, fileName)
		if err != nil {
			return "", fmt.Errorf("file name: %w", err)
		}
		names = append(names, name)
	}

	relPath, err := joinNames(names...)
	if err != nil {
		return "", err
	}
	return path.Join(fileRoot, relPath), nil
}

// ReadItemPath is ReadPath for a request that acts on one named file or folder. The name is
// required, so such a request can never act on the file root itself, or on the sibling
// files (".info_", ".rsrc_", ".incomplete") that would then sit outside it.
func ReadItemPath(fileRoot string, filePath, fileName []byte, decoder *encoding.Decoder) (string, error) {
	if len(fileName) == 0 {
		return "", fmt.Errorf("%w: missing file name", ErrInvalidPath)
	}
	return ReadPath(fileRoot, filePath, fileName, decoder)
}

// IsUploadDir reports whether the last item of fp names an upload folder: one with "upload" in
// its name, in any case.
func IsUploadDir(fp hotline.FilePath) bool {
	if len(fp) == 0 {
		return false
	}
	return strings.Contains(strings.ToLower(fp[len(fp)-1]), "upload")
}

// endsAsPartial reports whether a name ends as the server's partial uploads do, in any letter
// case: a filesystem that ignores case would take the two for one file.
func endsAsPartial(name string) bool {
	n := len(name) - len(IncompleteFileSuffix)
	return n >= 0 && strings.EqualFold(name[n:], IncompleteFileSuffix)
}
