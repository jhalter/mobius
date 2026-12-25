package mobius

import (
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInvisibleCharactersDoNotHideADropBox(t *testing.T) {
	for r := rune(0x80); r <= 0xE0FFF; r++ {
		if unicode.In(r, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
			require.True(t, isDropBox("Files/D"+string(r)+"rop"+string(r)+" Box/x"), "%U", r)
		}
	}
	assert.False(t, isDropBox("Files/Drop/Box"))
}

// A filesystem that normalizes names takes these for "Drop Box" too.
func TestOtherFormsOfLettersDoNotHideADropBox(t *testing.T) {
	for _, name := range []string{
		"\uff24\uff52\uff4f\uff50 \uff22\uff4f\uff58", // full-width letters
		"Drop\u00a0Box",     // no-break space
		"Drop\u3000Box",     // ideographic space
		"\U0001d403rop Box", // mathematical bold D
	} {
		assert.True(t, isDropBox("Files/"+name+"/x"), "%q", name)
	}
	assert.False(t, isDropBox("Files/Dr\u00f6p Box/x"), "a different letter is a different name")
}
