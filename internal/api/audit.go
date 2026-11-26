package api

import (
	"net/http"
	"strconv"
	"time"

	"github.com/swapos-dev/swapos/internal/audit"
)

const (
	defaultAuditLimit = 100
	maxAuditLimit     = 1000
)

// auditAppend handles POST /v1/audit: one record in, 204 out.
func (h *handler) auditAppend(w http.ResponseWriter, r *http.Request) { h.appendAudit(w, r, nil) }

// appendAudit is auditAppend; stamp, when set, changes the decoded record before
// it is validated (the job socket sets the job id there).
func (h *handler) appendAudit(w http.ResponseWriter, r *http.Request, stamp func(*audit.Record)) {
	if h.audit == nil {
		writeErr(w, http.StatusNotImplemented, "the audit log is not available")
		return
	}
	var rec audit.Record
	if !decode(w, r, &rec, false) {
		return
	}
	if stamp != nil {
		stamp(&rec)
	}
	if err := rec.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid audit record: %v", err)
		return
	}
	if err := h.audit.Append(rec); err != nil {
		writeErr(w, http.StatusInternalServerError, "write audit record: %v", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// auditList handles GET /v1/audit?session=&decision=&since=&limit=.
func (h *handler) auditList(w http.ResponseWriter, r *http.Request) {
	if h.audit == nil {
		writeErr(w, http.StatusNotImplemented, "the audit log is not available")
		return
	}
	q := r.URL.Query()
	f := audit.Filter{Session: q.Get("session"), Decision: q.Get("decision"), Limit: defaultAuditLimit}
	if f.Decision != "" && !audit.ValidDecision(f.Decision) {
		writeErr(w, http.StatusBadRequest, "decision must be one of allow, ask, deny, error")
		return
	}
	if v := q.Get("since"); v != "" {
		d, err := parseDur("since", v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "%v", err)
			return
		}
		f.Since = time.Now().Add(-d)
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeErr(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		f.Limit = min(n, maxAuditLimit)
	}
	res, err := h.audit.Read(f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "read audit log: %v", err)
		return
	}
	writeJSON(w, http.StatusOK, AuditResponse(res))
}
