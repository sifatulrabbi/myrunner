package egressproxy

import (
	"context"
	"log/slog"

	"github.com/stripe/smokescreen/v2/pkg/smokescreen"
)

type decisionHandler struct {
	next    slog.Handler
	attrs   []slog.Attr
	refused func(source, destination, reason string)
}

func (h decisionHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h decisionHandler) Handle(ctx context.Context, r slog.Record) error {
	if h.refused != nil && r.Message == smokescreen.CanonicalProxyDecision {
		h.report(r)
	}
	return h.next.Handle(ctx, r)
}

func (h decisionHandler) report(r slog.Record) {
	fields := map[string]slog.Value{}
	for _, a := range h.attrs {
		fields[a.Key] = a.Value.Resolve()
	}
	r.Attrs(func(a slog.Attr) bool {
		fields[a.Key] = a.Value.Resolve()
		return true
	})
	allow, ok := fields[smokescreen.LogFieldAllow]
	if !ok || allow.Kind() != slog.KindBool || allow.Bool() {
		return
	}
	h.refused(
		fields[smokescreen.LogFieldInRemoteAddr].String(),
		fields[smokescreen.LogFieldRequestedHost].String(),
		fields[smokescreen.LogFieldDecisionReason].String(),
	)
}

func (h decisionHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return decisionHandler{next: h.next.WithAttrs(attrs), attrs: append(append([]slog.Attr{}, h.attrs...), attrs...), refused: h.refused}
}

func (h decisionHandler) WithGroup(name string) slog.Handler {
	return decisionHandler{next: h.next.WithGroup(name), refused: h.refused}
}
