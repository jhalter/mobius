package mobius

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTerminalAndFileLogging(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")
	var console, file bytes.Buffer
	logs := newServerLog("info", &console, &file, true)
	client := logs.Logger.With("remote_addr", "127.0.0.1:1234")
	client.Debug("hidden")
	client.Info("Connection established", "login", "guest")

	assert.Regexp(t, `^\d\d:\d\d:\d\d INFO +Connection established remote_addr=127\.0\.0\.1:1234 login=guest\n$`, console.String())
	assert.Regexp(t, `^time=\S+ level=INFO msg="Connection established" remote_addr=127\.0\.0\.1:1234 login=guest\n$`, file.String())
}

func TestTerminalLogLevels(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "1")
	for _, level := range []string{"debug", "error"} {
		t.Run(level, func(t *testing.T) {
			var console bytes.Buffer
			logs := newServerLog(level, &console, nil, true)
			logs.Logger.Debug("trace")
			logs.Logger.Warn("warning")
			logs.Logger.Error("failure")
			assert.Contains(t, console.String(), "ERROR failure")
			if level == "error" {
				assert.Equal(t, 1, strings.Count(console.String(), "\n"))
			} else {
				assert.Contains(t, console.String(), "DEBUG trace")
				assert.Contains(t, console.String(), "WARN")
			}
		})
	}
}

func TestStructuredLogging(t *testing.T) {
	for _, tc := range []struct {
		term  string
		isTTY bool
	}{
		{"dumb", true},
		{"xterm-256color", false},
	} {
		t.Run(tc.term, func(t *testing.T) {
			t.Setenv("TERM", tc.term)
			t.Setenv("CLICOLOR_FORCE", "1")
			var stdout, file bytes.Buffer
			logs := newServerLog("info", &stdout, &file, tc.isTTY)
			logs.Logger.Warn("Transfer failed", "size", 42)
			assert.Equal(t, stdout.String(), file.String())
			assert.Regexp(t, `^time=\S+ level=WARN msg="Transfer failed" size=42\n$`, stdout.String())
		})
	}
}
