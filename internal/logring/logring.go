package logring

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Entry is one captured server log record.
type Entry struct {
	Seq     uint64            `json:"seq"`
	Time    time.Time         `json:"time"`
	Level   string            `json:"level"`
	Message string            `json:"message"`
	Attrs   map[string]string `json:"attrs,omitempty"`
}

// Buffer is a fixed-capacity in-memory ring of recent log records.
type Buffer struct {
	mu       sync.Mutex
	capacity int
	entries  []Entry
	nextSeq  uint64
	dropped  uint64
}

func New(capacity int) *Buffer {
	if capacity <= 0 {
		capacity = 4096
	}
	return &Buffer{capacity: capacity}
}

func (b *Buffer) Append(entry Entry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextSeq++
	entry.Seq = b.nextSeq
	if len(b.entries) >= b.capacity {
		copy(b.entries, b.entries[1:])
		b.entries[len(b.entries)-1] = entry
		b.dropped++
		return
	}
	b.entries = append(b.entries, entry)
}

// Snapshot returns entries with Seq > afterSeq and level >= minLevel, keeping
// at most the newest limit entries.
func (b *Buffer) Snapshot(limit int, afterSeq uint64, minLevel slog.Level) ([]Entry, uint64, uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if limit <= 0 {
		limit = 200
	}
	out := make([]Entry, 0, min(limit, len(b.entries)))
	for _, entry := range b.entries {
		if entry.Seq <= afterSeq {
			continue
		}
		level := parseLevel(entry.Level)
		if level < minLevel {
			continue
		}
		out = append(out, cloneEntry(entry))
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, b.nextSeq, b.dropped
}

// Handler wraps a slog.Handler and appends records to a ring buffer before
// forwarding them to the original handler.
type Handler struct {
	next   slog.Handler
	buf    *Buffer
	attrs  []slog.Attr
	groups []string
}

func NewHandler(next slog.Handler, buf *Buffer) *Handler {
	return &Handler{next: next, buf: buf}
}

func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	if h.buf != nil {
		entry := Entry{
			Time:    r.Time,
			Level:   r.Level.String(),
			Message: r.Message,
			Attrs:   map[string]string{},
		}
		if entry.Time.IsZero() {
			entry.Time = time.Now()
		}
		for _, attr := range h.attrs {
			appendAttr(entry.Attrs, h.groups, attr)
		}
		r.Attrs(func(attr slog.Attr) bool {
			appendAttr(entry.Attrs, h.groups, attr)
			return true
		})
		if len(entry.Attrs) == 0 {
			entry.Attrs = nil
		}
		h.buf.Append(entry)
	}
	return h.next.Handle(ctx, r)
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &Handler{
		next:   h.next.WithAttrs(attrs),
		buf:    h.buf,
		attrs:  append(append([]slog.Attr{}, h.attrs...), attrs...),
		groups: append([]string{}, h.groups...),
	}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{
		next:   h.next.WithGroup(name),
		buf:    h.buf,
		attrs:  append([]slog.Attr{}, h.attrs...),
		groups: append(append([]string{}, h.groups...), name),
	}
}

func appendAttr(dst map[string]string, groups []string, attr slog.Attr) {
	attr.Value = attr.Value.Resolve()
	if attr.Equal(slog.Attr{}) {
		return
	}
	if attr.Value.Kind() == slog.KindGroup {
		prefix := append(append([]string{}, groups...), attr.Key)
		for _, child := range attr.Value.Group() {
			appendAttr(dst, prefix, child)
		}
		return
	}
	key := attr.Key
	if len(groups) > 0 {
		key = strings.Join(append(append([]string{}, groups...), attr.Key), ".")
	}
	if key == "" {
		return
	}
	lower := strings.ToLower(key)
	for _, sensitive := range []string{"token", "secret", "password", "pairing_code", "pin"} {
		if strings.Contains(lower, sensitive) {
			dst[key] = "[redacted]"
			return
		}
	}
	dst[key] = fmt.Sprint(attr.Value.Any())
}

func cloneEntry(entry Entry) Entry {
	if entry.Attrs == nil {
		return entry
	}
	attrs := make(map[string]string, len(entry.Attrs))
	for k, v := range entry.Attrs {
		attrs[k] = v
	}
	entry.Attrs = attrs
	return entry
}

func parseLevel(s string) slog.Level {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "DEBUG":
		return slog.LevelDebug
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
