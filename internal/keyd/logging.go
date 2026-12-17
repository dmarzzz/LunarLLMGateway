package keyd

import (
	"io"
	"log/slog"
)

// NewLogger returns keyd's JSON logger writing to w.
func NewLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, nil))
}

// hashPrefix shortens a key hash (never a key) to 8 hex chars for logs.
func hashPrefix(h string) string {
	if len(h) > 8 {
		return h[:8]
	}
	return h
}

// eventLog is the only way keyd writes logs. Its helpers take hash prefixes,
// model ids, statuses, byte sizes and costs; none accepts a request or
// response body, a key, or free-form upstream text, so prompts, completions
// and plaintext keys cannot reach the log.
type eventLog struct{ l *slog.Logger }

// request records one inference request.
func (e eventLog) request(route, prefix, model string, status int, reqBytes, respBytes int, costNano int64, outcome string) {
	e.l.Info("request",
		slog.String("route", route),
		slog.String("key", prefix),
		slog.String("model", model),
		slog.Int("status", status),
		slog.Int("req_bytes", reqBytes),
		slog.Int("resp_bytes", respBytes),
		slog.Int64("cost_nano_usd", costNano),
		slog.String("outcome", outcome),
	)
}

// rejected records a request refused before any upstream call.
func (e eventLog) rejected(route, prefix string, status int, reason string) {
	e.l.Info("rejected",
		slog.String("route", route),
		slog.String("key", prefix),
		slog.Int("status", status),
		slog.String("reason", reason),
	)
}

// mgmt records one management API call.
func (e eventLog) mgmt(op, prefix string, status int) {
	e.l.Info("mgmt", slog.String("op", op), slog.String("key", prefix), slog.Int("status", status))
}

// persistFailed records a state-file write failure (filesystem errors carry
// paths and syscalls only).
func (e eventLog) persistFailed(err error) {
	e.l.Error("persist_failed", slog.String("err", err.Error()))
}

// startup records the listening configuration.
func (e eventLog) startup(listen, stateDir, upstream string, models, keys int) {
	e.l.Info("startup",
		slog.String("listen", listen),
		slog.String("state_dir", stateDir),
		slog.String("upstream", upstream),
		slog.Int("models", models),
		slog.Int("keys", keys),
	)
}

// lifecycle records a process lifecycle event with a fixed message.
func (e eventLog) lifecycle(msg string) { e.l.Info(msg) }
