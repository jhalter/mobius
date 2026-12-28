package mobius

import (
	"math/rand"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// hostileYAMLText holds text that yaml.v3 cannot read back when it is written as a plain string,
// and text that it can.
var hostileYAMLText = []string{
	"\tindented\nsecond line", // a block whose first line begins with a tab does not load
	"\n\nbody\n",              // a block loses the line feeds it begins with
	"\u2028first\nsecond",
	"<<", // a merge key, when it is the key of a map
	"<<\n",
	"plain", "", " lead", "trail \n ", "a\r\nb", "a: b\nc: d", "- a", "#x", "~", "null", "123",
	"caf\x8e", "caf\x8e\nx", // Mac Roman, which is not UTF-8
}

func TestYAMLText_ReadsBackWhatWasWritten(t *testing.T) {
	type written struct {
		Keys  map[yamlText]yamlText `yaml:"Keys"`
		Value yamlText              `yaml:"Value"`
	}
	type read struct {
		Keys  map[string]string `yaml:"Keys"`
		Value string            `yaml:"Value"`
	}
	roundTrip := func(t *testing.T, text string) {
		t.Helper()
		out, err := yaml.Marshal(written{Keys: map[yamlText]yamlText{yamlText(text): yamlText(text)}, Value: yamlText(text)})
		require.NoError(t, err, "%q", text)
		var got read
		require.NoError(t, yaml.Unmarshal(out, &got), "%q was written as:\n%s", text, out)
		require.Equal(t, read{Keys: map[string]string{text: text}, Value: text}, got, "%q was written as:\n%s", text, out)
	}

	for _, text := range hostileYAMLText {
		roundTrip(t, text)
	}

	// Short strings of the characters that YAML treats specially.
	alphabet := []string{"\n", "\t", " ", "\r", "<", "a", ":", "-", "#", "\u2028", "\u2029", "\u0085", "\x8e", "'", `"`, "|", ">", `\`, "\x00", "\ufeff", "~", "0"}
	rng := rand.New(rand.NewSource(1))
	for range 20000 {
		var text string
		for n := rng.Intn(6); n > 0; n-- {
			text += alphabet[rng.Intn(len(alphabet))]
		}
		roundTrip(t, text)
	}
}

// Text that yaml.v3 reads back as it is stays as yaml.v3 writes it, so the files keep their look.
func TestYAMLText_LeavesOrdinaryTextAlone(t *testing.T) {
	for _, text := range []string{"plain", "", "two words", "a\rb", "123", "true", "caf\x8e", "<<x", "é"} {
		want, err := yaml.Marshal(map[string]string{text: text})
		require.NoError(t, err)
		got, err := yaml.Marshal(map[yamlText]yamlText{yamlText(text): yamlText(text)})
		require.NoError(t, err)
		assert.Equal(t, string(want), string(got), "%q", text)
	}
}

func TestMarshalYAML_RefusesWhatCannotBeReadBack(t *testing.T) {
	out, err := marshalYAML(map[string]int{"ok": 1})
	require.NoError(t, err)
	assert.Equal(t, "ok: 1\n", string(out))

	// yaml.v3 writes this key bare and then reads it as a merge key.
	_, err = marshalYAML(map[string]int{"<<": 1})
	assert.ErrorContains(t, err, "cannot be read back")
}

// The layouts written to ThreadedNews.yaml and the account files are copies of the types they
// are read into: a field added to one and not the other would silently not be stored.
func TestYAMLLayoutsMatchTheirTypes(t *testing.T) {
	stored := func(v any) (fields []string) {
		typ := reflect.TypeOf(v)
		for i := range typ.NumField() {
			f := typ.Field(i)
			if tag := f.Tag.Get("yaml"); f.IsExported() && tag != "-" {
				fields = append(fields, f.Name+" "+tag)
			}
		}
		return fields
	}
	assert.Equal(t, stored(ThreadedNews{}), stored(threadedNewsYAML{}))
	assert.Equal(t, stored(NewsGrouping{}), stored(newsGroupingYAML{}))
	assert.Equal(t, stored(NewsArticle{}), stored(newsArticleYAML{}))
	assert.Equal(t, stored(Account{}), stored(accountYAML{}))
}

// Whatever text clients put into the news, the file written still loads, with the same text.
func TestThreadedNewsYAML_FileLoadsWhateverTextItHolds(t *testing.T) {
	for _, text := range hostileYAMLText {
		tn := newTestThreadedNews(t)
		name := text
		if name == "" {
			name = "unnamed" // an item cannot have an empty name
		}
		require.NoError(t, tn.CreateGrouping(nil, name, newsCategory), "%q", text)
		require.NoError(t, tn.CreateGrouping([]string{"Archive"}, name, newsBundle), "%q", text)
		require.NoError(t, tn.PostArticle([]string{name}, 0, NewsArticle{Title: text, Poster: text, Data: text, Flavor: text}), "%q", text)

		loaded, err := NewThreadedNewsYAML(tn.filePath)
		require.NoError(t, err, "%q was written as:\n%s", text, readNewsFile(t, tn))
		assert.Equal(t, tn.ThreadedNews, loaded.ThreadedNews, "%q", text)
		art := loaded.GetArticle([]string{name}, 1)
		require.NotNil(t, art, "%q", text)
		assert.Equal(t, []string{text, text, text, text}, []string{art.Title, art.Poster, art.Data, art.Flavor})
		assert.Equal(t, newsBundle, loaded.NewsItem([]string{"Archive", name}).Type, "%q", text)
	}
}

func TestYAMLAccountManager_FileLoadsWhateverNameItHolds(t *testing.T) {
	for _, name := range hostileYAMLText {
		dir := t.TempDir()
		am := emptyAccountManager(dir)
		require.NoError(t, am.Create(Account{Login: "bob", Name: name}), "%q", name)

		loaded, err := NewYAMLAccountManager(dir)
		require.NoError(t, err, "%q", name)
		require.NotNil(t, loaded.Get("bob"), "%q", name)
		assert.Equal(t, name, loaded.Get("bob").Name)
	}
}

func TestBanFile_FileLoadsWhateverNameIsBanned(t *testing.T) {
	for _, name := range hostileYAMLText {
		path := filepath.Join(t.TempDir(), "Banlist.yaml")
		bf, err := NewBanFile(path)
		require.NoError(t, err)
		require.NoError(t, bf.BanNickname(name), "%q", name)
		require.NoError(t, bf.BanUsername(name), "%q", name)

		loaded, err := NewBanFile(path)
		require.NoError(t, err, "%q", name)
		assert.True(t, loaded.IsNicknameBanned(name), "%q", name)
		assert.True(t, loaded.IsUsernameBanned(name), "%q", name)
	}
}
