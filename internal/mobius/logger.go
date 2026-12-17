package mobius

import (
	"io"
	"log/slog"
	"os"
	"time"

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
	Logger *slog.Logger
	file   *slog.Logger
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
	return newServerLog(logLevel, os.Stdout, file)
}

func newServerLog(logLevel string, stdout, file io.Writer) *ServerLog {
	out := stdout
	if file != nil {
		out = io.MultiWriter(stdout, file)
	} else {
		file = io.Discard
	}
	opts := &slog.HandlerOptions{
		Level: logLevels[logLevel],
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				// Remove milliseconds to save a few columns.
				a.Value = slog.StringValue(a.Value.Time().Format(time.RFC3339))
			}
			return a
		},
	}
	return &ServerLog{
		Logger: slog.New(slog.NewTextHandler(out, opts)),
		file:   slog.New(slog.NewTextHandler(file, opts)),
	}
}
