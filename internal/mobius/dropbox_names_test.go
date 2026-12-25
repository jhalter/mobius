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
