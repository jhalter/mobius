package mobius

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"unicode"

	"github.com/jhalter/mobius/hotline"
)

// Startup replaces the startup records on interactive stdout only.
func (l *ServerLog) Startup(srv *hotline.Server, version, configDir string) {
	if !l.Logger.Enabled(context.Background(), slog.LevelInfo) {
		return
	}
	host := srv.NetInterface
	if host == "" {
		host = "0.0.0.0"
	}

	logger := l.Logger
	if l.terminal != nil {
		_, _ = fmt.Fprint(l.terminal, startupBanner(srv, version, configDir, host, l.width))
		if l.file == nil {
			return
		}
		logger = l.file
	}
	logger.Info("Hotline server started", "version", version, "config", configDir, "interface", host, "port", srv.Port, "fileTransferPort", srv.Port+1)
	if srv.TLSConfig != nil {
		logger.Info("TLS enabled", "port", srv.TLSPort, "fileTransferPort", srv.TLSPort+1)
	}
}

func startupBanner(srv *hotline.Server, version, configDir, host string, width int) string {
	var red, bold, reset string
	if os.Getenv("NO_COLOR") == "" {
		// Match the Hotline client's welcome banner (ANSI color 196).
		red, bold, reset = "\033[38;5;196m", "\033[1m", "\033[0m"
	}

	var b strings.Builder
	b.WriteByte('\n')
	b.WriteString(red)
	// The wordmark spans 48 columns plus the two-column margin.
	if width == 0 || width >= 50 {
		b.WriteString(`  ███╗   ███╗ ██████╗ ██████╗ ██╗██╗   ██╗███████╗
  ████╗ ████║██╔═══██╗██╔══██╗██║██║   ██║██╔════╝
  ██╔████╔██║██║   ██║██████╔╝██║██║   ██║███████╗
  ██║╚██╔╝██║██║   ██║██╔══██╗██║██║   ██║╚════██║
  ██║ ╚═╝ ██║╚██████╔╝██████╔╝██║╚██████╔╝███████║
  ╚═╝     ╚═╝ ╚═════╝ ╚═════╝ ╚═╝ ╚═════╝ ╚══════╝
`)
	}
	fmt.Fprintf(&b, "  %s∞  Mobius Hotline Server%s  %s\n\n", bold, reset, terminalText(version))
	fmt.Fprintf(&b, "  %sServer%s     %s\n", red, reset, terminalText(srv.Config.Name))
	endpoint := func(label string, port, tlsPort int) {
		fmt.Fprintf(&b, "  %s%-9s%s  %s:%d", red, label, reset, terminalText(host), port)
		if srv.TLSConfig != nil {
			fmt.Fprintf(&b, "  ·  TLS %d", tlsPort)
		}
		b.WriteByte('\n')
	}
	endpoint("Hotline", srv.Port, srv.TLSPort)
	endpoint("Transfers", srv.Port+1, srv.TLSPort+1)
	fmt.Fprintf(&b, "  %sConfig%s     %s\n\n", red, reset, terminalText(configDir))
	return b.String()
}

// Keep control characters from configuration and flags out of the terminal.
func terminalText(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, s)
}
