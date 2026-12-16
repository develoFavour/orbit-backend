// Package logging builds the process-wide structured logger.
//
// Logs are key/value records, never free-form sentences, so a log line can be
// filtered and searched by field (for example request_id or delivery_id).
package logging

import (
	"io"
	"log/slog"
)

// New returns a slog logger. In development it writes human-readable text;
// in every other environment it writes one JSON object per line, which is what
// log collectors expect.
func New(w io.Writer, env string, level slog.Level) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}

	var handler slog.Handler
	if env == "development" {
		handler = slog.NewTextHandler(w, opts)
	} else {
		handler = slog.NewJSONHandler(w, opts)
	}

	return slog.New(handler)
}
