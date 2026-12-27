package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jhalter/hotline"
	"github.com/jhalter/mobius/internal/mobius"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartupBannerFallback(t *testing.T) {
	want, err := cfgTemplate.ReadFile("mobius/config/banner.gif")
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(want, []byte("GIF")))

	for _, tt := range []struct {
		name     string
		settings string
	}{
		{"legacy JPEG", "BannerFile: banner.jpg"},
		{"no banner setting", ""},
		{"empty file", "BannerFile: empty.gif"},
		{"unsupported extension", "BannerFile: banner.png"},
		{"oversized file", "BannerFile: large.jpg"},
		{"missing directory", "BannerDirectory: banners"},
		{"no usable directory or file", "BannerDirectory: banners\nBannerFile: empty.gif"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, "config.yaml")
			require.NoError(t, os.WriteFile(configPath, []byte("Name: Test\nDescription: Test\nFileRoot: files\n"+tt.settings), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "empty.gif"), nil, 0600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "banner.png"), []byte("png"), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "large.jpg"), make([]byte, 262141), 0600))
			cfg, err := mobius.LoadConfig(configPath)
			require.NoError(t, err)
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			srv, err := mobius.NewServer(mobius.WithConfig(*cfg), mobius.WithLogger(logger))
			require.NoError(t, err)
			loader := loadBanners(dir, srv)
			assert.Contains(t, logs.String(), "level=WARN")
			assert.Contains(t, logs.String(), "using default banner.gif")
			assert.NoFileExists(t, filepath.Join(dir, "banner.gif"))

			cc := &mobius.ClientConn{Server: srv, Account: &mobius.Account{}, Logger: logger, Version: 190}
			request := mobius.NewTransaction(hotline.TranAgreed, cc.ID)
			var types []string
			for _, response := range mobius.HandleTranAgreed(cc, &request) {
				if response.Type == hotline.TranServerBanner {
					types = append(types, string(response.Field(hotline.FieldBannerType).Data))
				}
			}
			assert.Equal(t, []string{"GIFf"}, types)
			assert.Equal(t, want, cc.Banner().Data)
			if cfg.BannerFile == "banner.jpg" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "banner.jpg"), []byte("restored"), 0600))
				require.NoError(t, loader.Reload())
				assert.Equal(t, mobius.BannerImage{Data: []byte("restored"), TypeCode: "JPEG"}, cc.Banner())
			}
		})
	}
}

// Exercise production announcements, reload callbacks, download requests, and
// transfer sockets together, with both image formats alive across pool changes.
func TestBannerSessionReloadAndTransfer(t *testing.T) {
	dir := t.TempDir()
	banners := filepath.Join(dir, "banners")
	require.NoError(t, os.Mkdir(banners, 0700))
	jpeg := []byte("original JPEG banner")
	gif := []byte("new GIF banner, a different size")
	require.NoError(t, os.WriteFile(filepath.Join(banners, "one.jpg"), jpeg, 0600))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := mobius.NewServer(mobius.WithConfig(mobius.Config{BannerDirectory: "banners"}), mobius.WithLogger(logger))
	require.NoError(t, err)
	loader := loadBanners(dir, srv)
	reload := (&reloadPlan{files: []namedReloader{{"banner", loader}}, logger: logger}).run
	api := mobius.NewAPIServer(srv, nil, reload, logger, "")

	ctx, cancel := context.WithCancel(context.Background())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- srv.ServeFileTransfers(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		select {
		case err := <-done:
			assert.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Error("banner transfer service did not stop")
		}
	})
	newSession := func() *mobius.ClientConn {
		cc := &mobius.ClientConn{
			Server: srv, Account: &mobius.Account{Login: "guest", Name: "Guest"}, Logger: logger, Version: 190,
			ClientFileTransferMgr: mobius.NewClientFileTransferMgr(),
		}
		srv.ClientMgr.Add(cc) // transfers are only served to connected sessions
		return cc
	}
	announce := func(cc *mobius.ClientConn, want string) {
		t.Helper()
		request := mobius.NewTransaction(hotline.TranAgreed, cc.ID)
		responses := mobius.HandleTranAgreed(cc, &request)
		var types []string
		for _, response := range responses {
			if response.Type == hotline.TranServerBanner {
				types = append(types, string(response.Field(hotline.FieldBannerType).Data))
			}
		}
		require.Equal(t, []string{want}, types)
	}
	requestDownload := func(cc *mobius.ClientConn) mobius.Transaction {
		t.Helper()
		request := mobius.NewTransaction(hotline.TranDownloadBanner, cc.ID)
		responses := mobius.HandleDownloadBanner(cc, &request)
		require.Len(t, responses, 1)
		return responses[0]
	}
	oldSession := newSession()
	announce(oldSession, "JPEG")
	// Change both format and size after announcement, before requesting download.
	require.NoError(t, os.Remove(filepath.Join(banners, "one.jpg")))
	require.NoError(t, os.WriteFile(filepath.Join(banners, "two.gif"), gif, 0600))
	reload() // The same callback used by SIGHUP.
	oldReply := requestDownload(oldSession)
	newClient := newSession()
	newReply := requestDownload(newClient) // Download before announcement selects lazily.
	announce(newClient, "GIFf")
	// A session is told of its banner once, 121 Agreed being taken once; it keeps that banner.
	assert.Equal(t, jpeg, oldSession.Banner().Data)

	// Reload through the API after transfer registration, before opening sockets.
	require.NoError(t, os.WriteFile(filepath.Join(banners, "two.gif"), []byte("third image"), 0600))
	rr := httptest.NewRecorder()
	api.ReloadHandler(reload)(rr, httptest.NewRequest(http.MethodPost, "/api/v1/reload", nil))
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "third image", string(newSession().Banner().Data))
	for _, test := range []struct {
		reply mobius.Transaction
		want  []byte
	}{{oldReply, jpeg}, {newReply, gif}, {requestDownload(oldSession), jpeg}, {requestDownload(newClient), gif}} {
		size, err := test.reply.Field(hotline.FieldTransferSize).DecodeInt()
		require.NoError(t, err)
		assert.Equal(t, len(test.want), size)
		conn, err := net.DialTimeout("tcp", ln.Addr().String(), 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		header, err := hotline.TransferHeader{
			RefNum: [4]byte(test.reply.Field(hotline.FieldRefNum).Data), Type: hotline.TransferTypeBanner,
		}.MarshalBinary()
		require.NoError(t, err)
		_, err = conn.Write(header)
		require.NoError(t, err)
		payload := make([]byte, len(test.want))
		_, err = io.ReadFull(conn, payload)
		require.NoError(t, err)
		assert.Equal(t, test.want, payload)
		require.NoError(t, conn.Close())
	}
}
