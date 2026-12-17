package mobius

import (
	"bytes"
	"crypto/tls"
	"strings"
	"testing"

	"github.com/jhalter/mobius/hotline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartupTerminal(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	srv := &hotline.Server{
		Config:       hotline.Config{Name: "The Café"},
		NetInterface: "127.0.0.1",
		Port:         6500,
		TLSConfig:    &tls.Config{},
		TLSPort:      6600,
	}
	var stdout, file bytes.Buffer
	t.Setenv("TERM", "xterm-256color")
	logs := newServerLog("info", &stdout, &file, true)
	logs.width = 50
	logs.Startup(srv, "v1", "/config")

	banner := stdout.String()
	assert.Contains(t, banner, "\x1b[38;5;196m  ███╗   ███╗ ██████╗")
	assert.Contains(t, banner, "\x1b[38;5;196mServer\x1b[0m")
	assert.Contains(t, banner, "Mobius Hotline Server")
	assert.Contains(t, banner, "v1")
	assert.Contains(t, banner, "The Café")
	assert.Contains(t, banner, "127.0.0.1:6500  ·  TLS 6600")
	assert.Contains(t, banner, "127.0.0.1:6501  ·  TLS 6601")
	assert.Contains(t, banner, "/config")
	assert.NotContains(t, banner, "level=")

	records := strings.Split(strings.TrimSpace(file.String()), "\n")
	require.Len(t, records, 2)
	assert.Contains(t, records[0], `level=INFO msg="Hotline server started" version=v1 config=/config interface=127.0.0.1 port=6500 fileTransferPort=6501`)
	assert.Contains(t, records[1], `level=INFO msg="TLS enabled" port=6600 fileTransferPort=6601`)
	assert.NotContains(t, file.String(), "\x1b")

	logs.Logger.Info("next message")
	assert.Contains(t, stdout.String(), "next message")
	assert.Contains(t, file.String(), "next message")
}

func TestStartupNarrowMonochrome(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	srv := &hotline.Server{Config: hotline.Config{Name: "One\nLine\x1b[2J"}, Port: 5500}
	var stdout bytes.Buffer
	t.Setenv("TERM", "xterm-256color")
	logs := newServerLog("info", &stdout, nil, true)
	logs.width = 49
	logs.Startup(srv, "dev", "config")

	banner := stdout.String()
	assert.Contains(t, banner, "Mobius Hotline Server")
	assert.Contains(t, banner, "One Line")
	assert.Contains(t, banner, "0.0.0.0:5500")
	assert.Contains(t, banner, "0.0.0.0:5501")
	assert.NotContains(t, banner, "TLS")
	assert.NotContains(t, banner, "█")
	assert.NotContains(t, banner, "\x1b")
}

func TestStartupRedirected(t *testing.T) {
	var stdout, file bytes.Buffer
	logs := newServerLog("info", &stdout, &file, false)
	logs.Startup(&hotline.Server{Port: 5500}, "dev", "config")

	assert.Equal(t, file.String(), stdout.String())
	assert.Equal(t, 1, strings.Count(stdout.String(), "\n"))
	assert.Contains(t, stdout.String(), `level=INFO msg="Hotline server started" version=dev config=config interface=0.0.0.0 port=5500 fileTransferPort=5501`)
}

func TestStartupErrorLevel(t *testing.T) {
	var stdout, file bytes.Buffer
	t.Setenv("TERM", "xterm-256color")
	logs := newServerLog("error", &stdout, &file, true)
	logs.width = 80
	logs.Startup(&hotline.Server{}, "dev", "config")
	assert.Empty(t, stdout.String())
	assert.Empty(t, file.String())
}
