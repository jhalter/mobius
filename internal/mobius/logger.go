package mobius

import (
	"io"
	"log/slog"
	"os"
	"time"

	charmlog "charm.land/log/v2"
	"github.com/charmbracelet/colorprofile"
	"golang.org/x/term"
	"gopkg.in/natefinch/lumberjack.v2"
)

const (
	logMaxSize    = 100 // MB
	logMaxBackups = 3
	logMaxAge     = 365 // days
)

var logLevels = map[string]slog.Level{
	"debug": slog.LevelDebug,
	"info":  slog.LevelInfo,
	"error": slog.LevelError,
}

type ServerLog struct {
	Logger   *slog.Logger
	file     *slog.Logger
	terminal io.Writer
	width    int
}

func NewServerLog(logLevel, logFile string) *ServerLog {
	var file io.Writer
	// An empty Filename makes lumberjack write to a temp file.
	if logFile != "" {
		file = &lumberjack.Logger{
			Filename:   logFile,
			MaxSize:    logMaxSize,
			MaxBackups: logMaxBackups,
			MaxAge:     logMaxAge,
		}
	}
	fd := int(os.Stdout.Fd())
	logs := newServerLog(logLevel, os.Stdout, file, term.IsTerminal(fd))
	if logs.terminal != nil {
		logs.width, _, _ = term.GetSize(fd)
	}
	return logs
}

func newServerLog(logLevel string, stdout, file io.Writer, isTTY bool) *ServerLog {
	level := logLevels[logLevel]
	opts := &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				// Remove milliseconds to save a few columns.
				a.Value = slog.StringValue(a.Value.Time().Format(time.RFC3339))
			}
			return a
		},
	}
	if !isTTY || os.Getenv("TERM") == "dumb" {
		if file != nil {
			stdout = io.MultiWriter(stdout, file)
		}
		return &ServerLog{Logger: slog.New(slog.NewTextHandler(stdout, opts))}
	}

	console := charmlog.NewWithOptions(stdout, charmlog.Options{
		Level:           charmlog.Level(level),
		ReportTimestamp: true,
		TimeFormat:      time.TimeOnly,
	})
	if os.Getenv("NO_COLOR") != "" {
		// Suppress bold and faint escape sequences as well as color.
		console.SetColorProfile(colorprofile.NoTTY)
	}

	logs := &ServerLog{Logger: slog.New(console), terminal: stdout}
	if file != nil {
		// Format each record separately so terminal styling never reaches the file.
		structured := slog.NewTextHandler(file, opts)
		logs.file = slog.New(structured)
		logs.Logger = slog.New(slog.NewMultiHandler(console, structured))
	}
	return logs
}
