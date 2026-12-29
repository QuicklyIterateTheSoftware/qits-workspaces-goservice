package testkit

import (
	"context"
	"log/slog"
	"strings"
	"sync"
)

// LogRecords keeps what a service logged: its attributes, with the message as "msg".
type LogRecords struct {
	mu      sync.Mutex
	records []map[string]any
}

// Logger logs to h and keeps every record.
func (l *LogRecords) Logger(h slog.Handler) *slog.Logger { return slog.New(keepingHandler{h, l}) }

// With are the records whose message has part in it, oldest first.
func (l *LogRecords) With(part string) []map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for _, r := range l.records {
		if strings.Contains(r["msg"].(string), part) {
			out = append(out, r)
		}
	}
	return out
}

type keepingHandler struct {
	slog.Handler
	logs *LogRecords
}

func (h keepingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h keepingHandler) Handle(ctx context.Context, r slog.Record) error {
	kept := map[string]any{"msg": r.Message}
	r.Attrs(func(a slog.Attr) bool { kept[a.Key] = a.Value.Any(); return true })
	h.logs.mu.Lock()
	h.logs.records = append(h.logs.records, kept)
	h.logs.mu.Unlock()
	if h.Handler.Enabled(ctx, r.Level) {
		return h.Handler.Handle(ctx, r)
	}
	return nil
}

func (h keepingHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return keepingHandler{h.Handler.WithAttrs(as), h.logs}
}

func (h keepingHandler) WithGroup(name string) slog.Handler {
	return keepingHandler{h.Handler.WithGroup(name), h.logs}
}
