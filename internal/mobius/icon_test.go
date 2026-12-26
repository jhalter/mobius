package mobius

import (
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An oversized icon field was copied into other clients' user lists, where the extra bytes were
// read as the flags and name: a guest could appear as a red "admin" under any nickname.
func TestE2E_IconFieldCannotForgeUserListEntry(t *testing.T) {
	s := startE2EServer(t)
	observer := connectE2ENamed(t, s.addr, "observer", "guest", "")
	// Connect returns before the server has processed the login. A reply proves the observer is
	// registered, so it cannot miss the forger's login notification below.
	observer.roundTrip(newReq(hotline.TranGetUserNameList))
	forger := connectE2ENamed(t, s.addr, "forger", "guest", "")

	// Wait for the observer to be told of the forger's arrival, so that the notice it waits for
	// below is the one of the forged update.
	observer.waitFor(hotline.TranNotifyChangeUser)

	forged := []byte{
		0x00, 0x80, // icon
		0x00, 0x02, // flags: admin
		0x00, 0x05, // name length
		'A', 'd', 'm', 'i', 'n',
	}
	require.NoError(t, forger.client.Send(t.Context(), newReq(hotline.TranSetClientUserInfo,
		hotline.NewField(hotline.FieldUserName, []byte("forger")),
		hotline.NewField(hotline.FieldUserIconID, forged),
	)))
	observer.waitFor(hotline.TranNotifyChangeUser)

	list := observer.roundTrip(newReq(hotline.TranGetUserNameList))
	var names []string
	for _, f := range list.Fields {
		if f.Type != hotline.FieldUsernameWithInfo {
			continue
		}
		var u hotline.User
		err := u.UnmarshalBinary(f.Data)
		require.NoError(t, err)
		names = append(names, u.Name)
		assert.Len(t, f.Data, 8+len(u.Name), "an entry is exactly its header and name")
		if u.Name == "forger" {
			assert.Zero(t, u.Flags&0x02, "the admin flag must not be forged")
		}
	}
	assert.ElementsMatch(t, []string{"forger", "observer"}, names)
}

func TestSetIcon(t *testing.T) {
	cc := &ClientConn{}

	cc.SetIcon([]byte{0x01, 0x02})
	assert.Equal(t, []byte{0x01, 0x02}, cc.GetIcon())

	cc.SetIcon([]byte{0x00, 0x00, 0x03, 0x04})
	assert.Equal(t, []byte{0x03, 0x04}, cc.GetIcon(), "a 32-bit value keeps its low 16 bits")

	cc.SetIcon(nil)
	assert.Equal(t, []byte{0x03, 0x04}, cc.GetIcon(), "no field keeps the icon")

	cc.SetIcon([]byte{0x05})
	assert.Equal(t, []byte{0, 0x05}, cc.GetIcon(), "one byte is a number too")

	// As on the original servers, a field of any other size is the number 0. Its bytes are never
	// stored as they come.
	for _, odd := range [][]byte{{}, {0, 0, 6}, {0, 0x80, 0, 2, 0, 5, 'A'}} {
		cc.SetIcon([]byte{0x03, 0x04})
		cc.SetIcon(odd)
		assert.Equal(t, []byte{0, 0}, cc.GetIcon(), "length %d", len(odd))
	}

	field := []byte{0x07, 0x08}
	cc.SetIcon(field)
	field[0] = 0xFF
	assert.Equal(t, []byte{0x07, 0x08}, cc.GetIcon(), "the icon does not alias the request buffer")
}
