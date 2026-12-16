package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"

	"novuai-einvoice/internal/store"
)

// colorHandler is a compact slog.Handler that colourises the level token and
// attribute keys. Format: "15:04:05 INFO  mensaje clave=valor".
type colorHandler struct {
	mu    *sync.Mutex
	w     io.Writer
	st    *styler
	level slog.Leveler
	attrs []slog.Attr
	group string
}

func newColorHandler(w io.Writer, level slog.Leveler) *colorHandler {
	return &colorHandler{mu: &sync.Mutex{}, w: w, st: newStyler(w), level: level}
}

func (h *colorHandler) Enabled(_ context.Context, l slog.Level) bool {
	min := slog.LevelInfo
	if h.level != nil {
		min = h.level.Level()
	}
	return l >= min
}

func (h *colorHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	if h.st.enabled {
		// A progress spinner may own the current row: start on a clean line.
		b.WriteString(clearLine)
	}
	b.WriteString(h.st.dim(r.Time.Format("15:04:05")))
	b.WriteByte(' ')
	b.WriteString(h.st.paint(levelColor(r.Level), fmt.Sprintf("%-5s", r.Level.String())))
	b.WriteByte(' ')
	b.WriteString(r.Message)
	for _, a := range h.attrs {
		writeAttr(&b, h.st, h.group, a)
	}
	r.Attrs(func(a slog.Attr) bool {
		writeAttr(&b, h.st, h.group, a)
		return true
	})
	b.WriteByte('\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

func (h *colorHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	clone := *h
	clone.attrs = append(append([]slog.Attr(nil), h.attrs...), attrs...)
	return &clone
}

func (h *colorHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	clone := *h
	clone.group = name + "."
	return &clone
}

func writeAttr(b *strings.Builder, st *styler, group string, a slog.Attr) {
	if a.Equal(slog.Attr{}) {
		return
	}
	b.WriteByte(' ')
	b.WriteString(st.dim(group + a.Key + "="))
	b.WriteString(fmt.Sprint(a.Value.Any()))
}

func levelColor(l slog.Level) string {
	switch {
	case l >= slog.LevelError:
		return ansiRed
	case l >= slog.LevelWarn:
		return ansiYellow
	default:
		return ansiCyan
	}
}

// sqliteLogHandler tees slog records to both a primary handler and SQLite.
type sqliteLogHandler struct {
	next  slog.Handler
	store *store.Store
	attrs []slog.Attr
	group string
}

func newSQLiteLogHandler(next slog.Handler, st *store.Store) slog.Handler {
	if st == nil {
		return next
	}
	return &sqliteLogHandler{next: next, store: st}
}

func (h *sqliteLogHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.next.Enabled(ctx, l)
}

func (h *sqliteLogHandler) Handle(ctx context.Context, r slog.Record) error {
	err := h.next.Handle(ctx, r)
	fields := map[string]any{}
	for _, a := range h.attrs {
		addAttrField(fields, h.group, a)
	}
	r.Attrs(func(a slog.Attr) bool {
		addAttrField(fields, h.group, a)
		return true
	})
	raw, mErr := json.Marshal(fields)
	if mErr != nil {
		raw = []byte("{}")
	}
	// Fail-open: never block or recurse if SQLite fails during logging.
	_ = h.store.RecordLog(r.Level.String(), r.Message, string(raw), r.Time)
	return err
}

func (h *sqliteLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}
	return &sqliteLogHandler{
		next:  h.next.WithAttrs(attrs),
		store: h.store,
		attrs: append(append([]slog.Attr(nil), h.attrs...), attrs...),
		group: h.group,
	}
}

func (h *sqliteLogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &sqliteLogHandler{
		next:  h.next.WithGroup(name),
		store: h.store,
		attrs: h.attrs,
		group: h.group + name + ".",
	}
}

func addAttrField(dst map[string]any, group string, a slog.Attr) {
	if a.Equal(slog.Attr{}) {
		return
	}
	dst[group+a.Key] = fmt.Sprint(a.Value.Any())
}
