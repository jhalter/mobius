package mobius

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLiveDownloadLimits(t *testing.T) {
	s := newQueueTestServer(1, 1)
	a, b := newQueueTestClient(s), newQueueTestClient(s)
	first, _ := queueDownload(t, a, "first")
	second, _ := queueDownload(t, a, "second")
	third, _ := queueDownload(t, b, "third")
	s.ApplyLiveConfig(&Config{MaxDownloads: 2, MaxDownloadsPerClient: 1})
	assert.False(t, isReady(second))
	assert.True(t, isReady(third))
	assert.Equal(t, []int{0}, sentPositions(t, b)[third.RefNum])
	s.ApplyLiveConfig(&Config{MaxDownloads: 1})
	assert.True(t, isReady(first))
	s.Downloads.Release(third)
	assert.False(t, isReady(second))
	s.ApplyLiveConfig(&Config{})
	assert.True(t, isReady(second))
	s.Downloads.Release(first)
	s.Downloads.Release(second)
}

func TestLiveLimits(t *testing.T) {
	s := &Server{}
	ip := netip.MustParseAddr("192.0.2.1")
	require.True(t, s.acquireIPSession(ip))
	s.ApplyLiveConfig(&Config{MaxConnectionsPerIP: 1})
	assert.False(t, s.acquireIPSession(ip))
	s.ApplyLiveConfig(&Config{MaxConnectionsPerIP: 2})
	assert.True(t, s.acquireIPSession(ip))
	now := time.Now()
	var f floodCounter
	for range 5 {
		require.False(t, f.exceededAtLimit(now, 5))
	}
	require.False(t, f.exceededAtLimit(now, 1))
	assert.True(t, f.exceededAtLimit(now, 1))
	assert.False(t, f.exceededAtLimit(now, 0))
}

func TestLiveFileFiltersAndMessageFormat(t *testing.T) {
	dir := t.TempDir()
	s, err := NewServer(WithConfig(Config{FileRoot: dir}))
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "hidden"), 0700))
	board := filepath.Join(t.TempDir(), "board")
	require.NoError(t, os.WriteFile(board, []byte("existing"), 0600))
	s.MessageBoard, err = NewFlatNews(board)
	require.NoError(t, err)
	cc := &ClientConn{Server: s, Account: &Account{}, Logger: NewTestLogger()}
	cc.Account.Access.Set(hotline.AccessNewsPostArt)
	req := NewTransaction(hotline.TranGetFileNameList, 1)
	require.Len(t, HandleGetFileNameList(cc, &req)[0].Fields, 1)
	cfg := Config{IgnoreFiles: []string{"^hidden$"}, FileRoot: "other", Encoding: "utf8", NewsDateFormat: "STAMP", NewsDelimiter: "%s [%s] %s---"}
	s.ApplyLiveConfig(&cfg)
	cfg.IgnoreFiles[0] = "changed"
	assert.Equal(t, dir, cc.FileRoot())
	assert.Empty(t, s.liveConfig().Encoding)
	assert.Empty(t, HandleGetFileNameList(cc, &req)[0].Fields)
	post := NewTransaction(hotline.TranOldPostNews, 1, hotline.NewField(hotline.FieldData, []byte("hello")))
	HandleTranOldPostNews(cc, &post)
	data, err := os.ReadFile(board)
	require.NoError(t, err)
	assert.Contains(t, string(data), "[STAMP] hello---\rexisting")
	assert.Equal(t, "---\r", string(s.messageBoardPostEnd()))
	s.ApplyLiveConfig(&Config{NewsDelimiter: "no body placeholder"})
	assert.Nil(t, s.messageBoardPostEnd())
}

func TestLiveTrackerRegistration(t *testing.T) {
	calls := make(chan RegisterCall, 10)
	mock := &MockTrackerRegistrar{RegisterFunc: func(addr string, tr *hotline.TrackerRegistration) error {
		calls <- RegisterCall{addr, tr}
		return nil
	}}
	cfg := Config{Name: "old", Description: "original", Trackers: []string{"old.test:5499"}, EnableTrackerRegistration: true}
	s, err := NewServer(WithConfig(cfg), WithTrackerRegistrar(mock), WithLogger(NewTestLogger()))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.registerWithTrackers(ctx) }()
	defer func() { cancel(); <-done }()
	check := func() {
		t.Helper()
		select {
		case call := <-calls:
			assert.Equal(t, cfg.Trackers[0], call.Tracker)
			assert.Equal(t, cfg.Name, call.Registration.Name)
			assert.Equal(t, cfg.Description, call.Registration.Description)
		case <-time.After(3 * time.Second):
			t.Fatal("registration did not refresh")
		}
	}
	check()
	cfg.Name, cfg.Description = "new", "updated"
	cfg.Trackers = []string{"new.test:5499:password"}
	s.ApplyLiveConfig(&cfg)
	check()
	cfg.EnableTrackerRegistration = false
	s.ApplyLiveConfig(&cfg)
	s.registerWithAllTrackers()
	assert.Empty(t, calls)
	cfg.EnableTrackerRegistration = true
	s.ApplyLiveConfig(&cfg)
	check()
}

func TestLiveBannerSource(t *testing.T) {
	dir := t.TempDir()
	writeTestBanner(t, dir, "one.gif", "first")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "pool"), 0700))
	writeTestBanner(t, filepath.Join(dir, "pool"), "two.jpg", "second")
	s := &Server{Config: Config{BannerFile: "one.gif", BannerURL: "https://one.test"}, Logger: NewTestLogger()}
	r := NewBannerReloader(dir, s)
	require.NoError(t, r.Reload())
	first := &ClientConn{Server: s}
	old := first.Banner()
	require.Equal(t, "https://one.test", old.URL)
	require.NoError(t, r.ReloadConfig(&Config{BannerDirectory: "pool", BannerURL: "https://two.test"}))
	second := &ClientConn{Server: s}
	selected := second.Banner()
	assert.Equal(t, "second", string(selected.Data))
	assert.Equal(t, "https://two.test", selected.URL)
	assert.Equal(t, old, first.Banner())
	require.Error(t, r.ReloadConfig(&Config{BannerFile: "missing.jpg"}))
	assert.Equal(t, selected, (&ClientConn{Server: s}).Banner())
	require.NoError(t, r.ReloadConfig(&Config{BannerFile: "one.gif"}))
	assert.Equal(t, selected, second.Banner())
	assert.Empty(t, (&ClientConn{Server: s}).Banner().URL)
}

func TestLiveConfigConcurrentReaders(t *testing.T) {
	s, err := NewServer()
	require.NoError(t, err)
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() {
			for range 1000 {
				cfg := s.liveConfig()
				assert.Equal(t, cfg.Name, cfg.Description)
				_ = s.messageBoardPostEnd()
			}
		})
	}
	for range 500 {
		s.ApplyLiveConfig(&Config{Name: "A", Description: "A", NewsDelimiter: "%s%s%s!"})
		s.ApplyLiveConfig(&Config{Name: "B", Description: "B"})
	}
	group.Wait()
}

func TestFailedBanReloadKeepsBans(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bans.yaml")
	b, err := NewBanFile(path)
	require.NoError(t, err)
	require.NoError(t, b.Add("192.0.2.1", nil))
	require.NoError(t, os.WriteFile(path, []byte("banList: ["), 0600))
	require.Error(t, b.Reload())
	ok, _ := b.IsBanned("192.0.2.1")
	assert.True(t, ok)
}
