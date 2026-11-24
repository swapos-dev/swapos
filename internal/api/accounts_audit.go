package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/swapos-dev/swapos/internal/audit"
)

// AccountAuditor stores the audit record of a mutating account route.
// *audit.AccountLog satisfies it.
type AccountAuditor interface {
	AppendAccount(audit.AccountRecord) error
}

// WithAccountAudit records every call of drain, undrain, refresh, expires,
// unlimit and switch (whatever its outcome) with the peer's uid and pid. A
// failed write is logged; it does not undo the call, which has been made by then.
func WithAccountAudit(a AccountAuditor) Option { return func(h *handler) { h.acctAudit = a } }

// WithLogger sets where the handlers log what they do not show a client.
func WithLogger(l *slog.Logger) Option {
	return func(h *handler) {
		if l != nil {
			h.log = l
		}
	}
}

// auditNote lets a handler add the request's own parameters to its audit record.
type auditNote struct{ detail string }

type noteKey struct{}

func auditNoteFrom(ctx context.Context) *auditNote {
	n, _ := ctx.Value(noteKey{}).(*auditNote)
	return n
}

// statusWriter remembers the status a handler answered with.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(c int) {
	w.code = c
	w.ResponseWriter.WriteHeader(c)
}

// audited wraps a mutating account route. Without an auditor it is the handler.
func (h *handler) audited(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.acctAudit == nil {
			fn(w, r)
			return
		}
		note := &auditNote{}
		r = r.WithContext(context.WithValue(r.Context(), noteKey{}, note))
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		fn(sw, r)
		rec := audit.AccountRecord{
			Time: time.Now(), Route: r.Pattern, Account: r.PathValue("name"), Job: r.PathValue("id"),
			PeerUID: -1, PeerPID: -1, Result: "ok", Status: sw.code, Detail: note.detail,
		}
		if p := PeerFrom(r.Context()); p.Known {
			rec.PeerUID, rec.PeerPID = int64(p.UID), int64(p.PID)
		}
		if sw.code >= 400 {
			rec.Result = "error"
		}
		if err := h.acctAudit.AppendAccount(rec); err != nil {
			h.log.Error("account audit write failed", "route", rec.Route, "error", err)
		}
	}
}
