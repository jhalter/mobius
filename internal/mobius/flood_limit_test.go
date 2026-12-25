package mobius

import (
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFloodCounter(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	f := floodCounter{limit: 3}
	for i := range 3 {
		assert.False(t, f.exceeded(start.Add(time.Duration(i)*time.Second)), "transaction %d", i+1)
	}
	assert.True(t, f.exceeded(start.Add(floodWindow)), "the window includes its last instant")

	f = floodCounter{limit: 3}
	for range 3 {
		assert.False(t, f.exceeded(start))
	}
	next := start.Add(floodWindow + time.Second)
	for range 3 {
		assert.False(t, f.exceeded(next), "a new window counts from zero")
	}
	assert.True(t, f.exceeded(next))

	unlimited := floodCounter{}
	for range 1000 {
		require.False(t, unlimited.exceeded(start))
	}
}

func TestE2E_FloodBan(t *testing.T) {
	const limit = 10
	s := startE2EServerWith(t, func(cfg *Config) { cfg.MaxTransactionsPerMinute = limit })
	c := connectE2ENamed(t, s.addr, "flooder", "guest", "")

	// connectE2ENamed also answers the agreement, which counts.
	for range limit - 1 {
		require.False(t, isError(c.roundTrip(newReq(hotline.TranGetUserNameList))))
	}
	banned, _ := s.srv.BanList.IsBanned("127.0.0.1")
	require.False(t, banned, "the limit itself is allowed")

	for range 2 {
		require.NoError(t, c.client.Send(t.Context(), newReq(hotline.TranGetUserNameList)))
	}
	var until *time.Time
	require.Eventually(t, func() bool {
		banned, until = s.srv.BanList.IsBanned("127.0.0.1")
		return banned
	}, 5*time.Second, 10*time.Millisecond)
	require.NotNil(t, until, "the ban is temporary")
	assert.WithinDuration(t, time.Now().Add(BanDuration), *until, 10*time.Second)

	assert.Eventually(t, func() bool { return len(s.srv.ClientMgr.List()) == 0 }, 5*time.Second, 10*time.Millisecond,
		"the session ends")

	c.mu.Lock()
	defer c.mu.Unlock()
	for _, tran := range c.incoming {
		assert.NotEqual(t, hotline.TranServerMsg, tran.Type, "the ban is not announced")
	}
}

// A flood ban does not shorten a longer ban of the same address.
func TestBanForFloodingKeepsLongerBan(t *testing.T) {
	later := time.Now().Add(24 * time.Hour)
	sooner := time.Now().Add(time.Minute)
	for name, tc := range map[string]struct {
		mgr  *stubBanMgr
		want []string
	}{
		"not banned":  {&stubBanMgr{}, []string{"192.0.2.1"}},
		"permanent":   {&stubBanMgr{ipBanned: true}, nil},
		"longer ban":  {&stubBanMgr{ipBanned: true, banUntil: &later}, nil},
		"shorter ban": {&stubBanMgr{ipBanned: true, banUntil: &sooner}, []string{"192.0.2.1"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := &Server{BanList: tc.mgr, Logger: NewTestLogger()}
			cc := &ClientConn{Server: srv, RemoteAddr: "192.0.2.1:5000", Logger: NewTestLogger()}
			srv.banForFlooding(cc, 10)
			assert.Equal(t, tc.want, tc.mgr.added)
		})
	}
}
