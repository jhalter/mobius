package mobius

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/jhalter/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeTestBanner(t *testing.T, dir, name, data string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(data), 0600))
}

func TestLoadBannerDirectory(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"a.JPG": "jpeg", "b.JpEg": "also jpeg", "c.GIF": "gif",
		".hidden.jpg": "hidden", "other.png": "png", "empty.gif": "",
	} {
		writeTestBanner(t, dir, name, data)
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "nested.jpg"), 0700))
	writeTestBanner(t, filepath.Join(dir, "nested.jpg"), "inside.jpg", "nested")
	var logs bytes.Buffer
	r := NewBannerReloader(dir, &Server{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	images, err := r.loadDirectory(dir)
	require.NoError(t, err)
	assert.Equal(t, []BannerImage{
		{Data: []byte("jpeg"), TypeCode: "JPEG"},
		{Data: []byte("also jpeg"), TypeCode: "JPEG"},
		{Data: []byte("gif"), TypeCode: "GIFf"},
	}, images)
	assert.Contains(t, logs.String(), "empty.gif")

	unreadable := filepath.Join(dir, "unreadable.jpg")
	require.NoError(t, os.WriteFile(unreadable, []byte("unreadable"), 0000))
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0600) })
	if _, err := os.ReadFile(unreadable); err != nil {
		images, err = r.loadDirectory(dir)
		require.NoError(t, err)
		assert.Len(t, images, 3)
		assert.Contains(t, logs.String(), "unreadable.jpg")
	}

	t.Run("skips symlinks", func(t *testing.T) {
		dir := t.TempDir()
		writeTestBanner(t, dir, "banner.jpg", "jpeg")
		if err := os.Symlink(filepath.Join(dir, "banner.jpg"), filepath.Join(dir, "link.jpg")); err != nil {
			t.Skipf("symlink creation is unavailable: %v", err)
		}
		r := NewBannerReloader(dir, &Server{Logger: NewTestLogger()})
		images, err := r.loadDirectory(dir)
		require.NoError(t, err)
		assert.Equal(t, []BannerImage{{Data: []byte("jpeg"), TypeCode: "JPEG"}}, images)
	})
}

func TestBannerReloaderFallbackAndRecovery(t *testing.T) {
	for _, absolute := range []bool{false, true} {
		name := "relative"
		if absolute {
			name = "absolute"
		}
		t.Run(name, func(t *testing.T) {
			configDir := t.TempDir()
			dir := filepath.Join(configDir, "banners")
			configuredDir := "banners"
			if absolute {
				configuredDir = dir
			}
			var logs bytes.Buffer
			srv := &Server{
				Config: Config{BannerFile: "fallback.gif", BannerDirectory: configuredDir},
				Logger: slog.New(slog.NewTextHandler(&logs, nil)),
			}
			r := NewBannerReloader(configDir, srv)
			newSession := func() *ClientConn { return &ClientConn{Server: srv} }
			require.ErrorContains(t, r.Reload(), "fallback.gif")
			writeTestBanner(t, configDir, "fallback.gif", "fallback")
			require.NoError(t, r.Reload(), "missing directory uses fallback")
			fallbackSession := newSession()
			fallback := fallbackSession.Banner()
			assert.Equal(t, BannerImage{Data: []byte("fallback"), TypeCode: "GIFf"}, fallback)
			assert.Contains(t, logs.String(), "Unable to load banner directory")

			require.NoError(t, os.Mkdir(dir, 0700))
			require.NoError(t, r.Reload(), "empty directory uses fallback")
			assert.Equal(t, fallback, newSession().Banner())
			writeTestBanner(t, dir, "only.jpg", "directory banner")
			require.NoError(t, r.Reload())
			directorySession := newSession()
			selected := directorySession.Banner()
			assert.Equal(t, BannerImage{Data: []byte("directory banner"), TypeCode: "JPEG"}, selected)
			assert.Equal(t, fallback, fallbackSession.Banner())

			require.NoError(t, os.Remove(filepath.Join(dir, "only.jpg")))
			require.NoError(t, r.Reload(), "directory becoming empty switches new sessions to fallback")
			assert.Equal(t, fallback, newSession().Banner())
			assert.Equal(t, selected, directorySession.Banner())

			writeTestBanner(t, dir, "new.jpg", "new directory banner")
			require.NoError(t, r.Reload())
			current := newSession().Banner()
			require.NoError(t, os.Remove(filepath.Join(dir, "new.jpg")))
			require.NoError(t, os.Remove(filepath.Join(configDir, "fallback.gif")))
			require.Error(t, r.Reload())
			assert.Equal(t, current, newSession().Banner(), "both sources failing retains previous pool")
			assert.Equal(t, selected, directorySession.Banner())
		})
	}
}

func TestBannerReloaderDirectoryOnly(t *testing.T) {
	dir := t.TempDir()
	srv := &Server{Config: Config{BannerDirectory: "."}, Logger: NewTestLogger()}
	r := NewBannerReloader(dir, srv)
	require.ErrorContains(t, r.Reload(), "fallback is not configured")
	writeTestBanner(t, dir, "one.jpeg", "one")
	require.NoError(t, r.Reload())
	assert.Equal(t, "one", string((&ClientConn{Server: srv}).Banner().Data))

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 20 {
				assert.NoError(t, r.Reload())
				assert.Equal(t, "one", string((&ClientConn{Server: srv}).Banner().Data))
			}
		})
	}
	wg.Wait()
}

func TestBannerReloaderSingleFile(t *testing.T) {
	dir := t.TempDir()
	srv := &Server{Config: Config{BannerFile: "banner.jpg"}, Logger: NewTestLogger()}
	r := NewBannerReloader(dir, srv)
	require.Error(t, r.Reload())
	cc := &ClientConn{Server: srv}
	for _, data := range []string{"first", "replacement with different size"} {
		writeTestBanner(t, dir, "banner.jpg", data)
		require.NoError(t, r.Reload())
		assert.Equal(t, data, string(srv.Banner()))
		assert.Equal(t, data, string(cc.Banner().Data))
	}
	writeTestBanner(t, dir, "banner.jpg", "last working banner")
	require.NoError(t, r.Reload())
	writeTestBanner(t, dir, "banner.jpg", "")
	require.Error(t, r.Reload())
	assert.Equal(t, "last working banner", string(srv.Banner()))
	require.NoError(t, os.Remove(filepath.Join(dir, "banner.jpg")))
	require.Error(t, r.Reload())
	assert.Equal(t, "last working banner", string(srv.Banner()))
}

func TestBannerSelection(t *testing.T) {
	images := []BannerImage{
		{Data: []byte("jpeg"), TypeCode: "JPEG"},
		{Data: []byte("longer gif"), TypeCode: "GIFf"},
	}
	srv := &Server{Config: Config{BannerDirectory: "banners"}}
	srv.SetBannerPool(images)
	for index, want := range images {
		cc := &ClientConn{Server: srv}
		calls := 0
		choose := func(n int) int {
			assert.Equal(t, len(images), n)
			calls++
			return index
		}
		assert.Equal(t, want, cc.selectBanner(choose))
		assert.Equal(t, want, cc.selectBanner(choose))
		assert.Equal(t, 1, calls, "choose only once per session")
		srv.SetBannerPool([]BannerImage{{Data: []byte("replacement"), TypeCode: "JPEG"}})
		assert.Equal(t, want, cc.Banner(), "existing session survives pool replacement")
		assert.Equal(t, "replacement", string((&ClientConn{Server: srv}).Banner().Data))
		srv.SetBannerPool(images)
	}

	// Publishing copies input data so callers cannot later change a session's image.
	images[0].Data[0] = 'X'
	assert.Equal(t, "jpeg", string((&ClientConn{Server: srv}).selectBanner(func(int) int { return 0 }).Data))

	empty := &ClientConn{Server: &Server{Config: Config{BannerDirectory: "banners"}}}
	assert.Empty(t, empty.Banner())
	empty.Server.SetBannerPool([]BannerImage{{Data: []byte("now available"), TypeCode: "JPEG"}})
	assert.Equal(t, "now available", string(empty.Banner().Data))
}

func TestBannerSelectionConcurrentReload(t *testing.T) {
	srv := &Server{Config: Config{BannerDirectory: "banners"}}
	images := []BannerImage{{Data: []byte("jpeg"), TypeCode: "JPEG"}, {Data: []byte("gif"), TypeCode: "GIFf"}}
	srv.SetBannerPool(images[:1])
	shared := &ClientConn{Server: srv}
	want := shared.Banner()
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 200 {
			srv.SetBannerPool(images[i%2 : i%2+1])
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 200 {
				cc := &ClientConn{Server: srv}
				got := cc.Banner()
				assert.Contains(t, images, got)
				assert.Equal(t, got, cc.Banner())
				assert.Equal(t, want, shared.Banner())
			}
		})
	}
	wg.Wait()
}

// Inspect each banner before publication to catch initialization after Add.
type inspectingBannerTransferMgr struct {
	FileTransferMgr
	inspect func(*FileTransfer)
}

func (m inspectingBannerTransferMgr) Add(ft *FileTransfer) {
	m.inspect(ft)
	m.FileTransferMgr.Add(ft)
}

func TestBannerTransferSnapshot(t *testing.T) {
	for _, directory := range []string{"", "banners"} {
		t.Run("directory="+directory, func(t *testing.T) {
			srv, err := NewServer(WithConfig(Config{BannerFile: "banner.jpg", BannerDirectory: directory}), WithLogger(NewTestLogger()))
			require.NoError(t, err)
			original := []byte("original banner")
			replacement := []byte("replacement with a different size")
			srv.SetBanner(original)
			srv.SetBannerPool([]BannerImage{{Data: original, TypeCode: "GIFf"}})
			srv.FileTransferMgr = inspectingBannerTransferMgr{
				FileTransferMgr: NewMemFileTransferMgr(),
				inspect: func(ft *FileTransfer) {
					assert.Equal(t, original, ft.bannerData)
					assert.Equal(t, uint32(len(original)), binary.BigEndian.Uint32(ft.TransferSize))
				},
			}
			cc := &ClientConn{Server: srv, Account: &Account{Login: "guest"}, ClientFileTransferMgr: NewClientFileTransferMgr()}
			srv.ClientMgr.Add(cc) // transfers are only served to connected sessions
			ft := cc.NewFileTransfer(BannerDownload, "", nil, nil, nil)
			srv.SetBanner(replacement)
			srv.SetBannerPool([]BannerImage{{Data: replacement, TypeCode: "JPEG"}})

			var header, payload bytes.Buffer
			header.Write(bannerTransferHeader(t, ft.RefNum))
			ctx, cancel := context.WithCancel(context.Background())
			cancel() // Skip the legacy transfer-close delay.
			require.NoError(t, srv.handleFileTransfer(ctx, readWriter{r: &header, w: &payload}))
			assert.Equal(t, original, payload.Bytes())
			_, err = srv.FileTransferMgr.Claim(ft.RefNum)
			assert.ErrorIs(t, err, ErrTransferUnknown, "the transfer was used up")
			if directory == "" {
				assert.Equal(t, replacement, cc.Banner().Data, "single-file sessions see successful reloads")
			} else {
				assert.Equal(t, original, cc.Banner().Data, "directory sessions keep their selection")
			}
		})
	}
}

func TestHandleTranAgreed_BannerURL(t *testing.T) {
	const link = "https://example.com/"
	bannerFields := func(config Config, version uint16) []hotline.Field {
		srv := &Server{Config: config, ClientMgr: NewMemClientMgr(), Logger: NewTestLogger()}
		if config.BannerFile != "" {
			srv.SetBanner([]byte("banner"))
		}
		cc := &ClientConn{Server: srv, Account: &Account{}, Logger: NewTestLogger(), Version: version}
		req := NewTransaction(hotline.TranAgreed, 0)
		for _, tran := range HandleTranAgreed(cc, &req) {
			if tran.Type == hotline.TranServerBanner {
				return tran.Fields
			}
		}
		return nil
	}

	assert.Equal(t, []hotline.Field{
		hotline.NewField(hotline.FieldBannerType, []byte("JPEG")),
		hotline.NewField(hotline.FieldBannerURL, []byte(link)),
	}, bannerFields(Config{BannerFile: "banner.jpg", BannerURL: link}, 151))
	assert.Empty(t, bannerFields(Config{BannerURL: link}, 151), "a link needs a banner")
	// Hotline Server 1.9.1 tells no client before version 151 of its banner, nor one that
	// logged in without a version.
	assert.Empty(t, bannerFields(Config{BannerFile: "banner.jpg", BannerURL: link}, 150))
	assert.Empty(t, bannerFields(Config{BannerFile: "banner.jpg", BannerURL: link}, 0))
}
