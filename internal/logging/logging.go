// Package logging provides a small, shared setup around the standard library's
// structured logger (log/slog) so every zf-gnmi binary configures logs the
// same way: a selectable level, a text or JSON handler, and a common default.
package logging

import (
	"io"
	"log/slog"
	"os"
	"strings"
)

// Options configures the logger built by Setup.
type Options struct {
	Level  string    // debug | info | warn | error (default info)
	Format string    // text | json (default text)
	Output io.Writer // defaults to os.Stderr
	// AddSource includes the source file:line of each call site when true.
	AddSource bool
}

// Setup builds a slog.Logger from opts, installs it as the process-wide default
// (so packages using slog.Info/Debug pick it up), and returns it.
func Setup(opts Options) *slog.Logger {
	w := opts.Output
	if w == nil {
		w = os.Stderr
	}
	ho := &slog.HandlerOptions{Level: ParseLevel(opts.Level), AddSource: opts.AddSource}

	var h slog.Handler
	if strings.EqualFold(strings.TrimSpace(opts.Format), "json") {
		h = slog.NewJSONHandler(w, ho)
	} else {
		h = slog.NewTextHandler(w, ho)
	}

	logger := slog.New(h)
	slog.SetDefault(logger)
	return logger
}

// ParseLevel maps a level name to a slog.Level, defaulting to Info for unknown
// or empty values.
func ParseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error", "err":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
