package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/ledger"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

const (
	maxBody        = 1 << 20 // request body cap
	defaultLogLine = 200
	maxLogLines    = 5000
	maxTreeDepth   = 64
)

// Limits of the event and notification routes.
const (
	MaxEventsFiltered    = 100 // events in one filtered answer
	DefaultNotifications = 100
	MaxNotifications     = 1000
	// MoreEventsHeader counts the matching events a filtered answer left out.
	MoreEventsHeader = "Swapos-More-Events"
)

var kindRe = regexp.MustCompile(`^[a-z][a-z0-9._]{0,63}$`)

// idRe: job ids start with a letter or digit, so "." and ".." (and hidden
// names) never reach a path that joins the id (logs, cgroups).
var idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Backend is what the handlers need from the daemon. *supervisor.Supervisor and
// *job.Store together satisfy it (see Combine); tests use a fake.
type Backend interface {
	SubmitWithSpec(ctx context.Context, sp supervisor.Spec, rs job.RunSpec) (*job.Job, error)
	Pause(ctx context.Context, id, reason string) error
	Resume(ctx context.Context, id string) error
	Retry(ctx context.Context, id string) error
	Cancel(ctx context.Context, id, reason string) error

	Get(ctx context.Context, id string) (*job.Job, error)
	List(ctx context.Context, states ...job.State) ([]*job.Job, error)
	Children(ctx context.Context, parentID string) ([]*job.Job, error)
	Events(ctx context.Context, jobID string) ([]job.Event, error)
}

// Combine joins the supervisor (operations) and the store (reads) into a Backend.
func Combine(s *supervisor.Supervisor, st *job.Store) Backend {
	return struct {
		*supervisor.Supervisor
		*job.Store
	}{s, st}
}

// LogsFunc returns the last `lines` lines of a job's transcript.
type LogsFunc func(ctx context.Context, jobID string, lines int) (string, error)

var allStates = map[job.State]bool{
	job.Queued: true, job.Running: true, job.SuspendedLimit: true, job.WaitingReset: true,
	job.Stalled: true, job.Overrun: true, job.Done: true, job.Failed: true,
	job.Cancelled: true, job.Paused: true,
}

// AuditLog is the policy audit store behind /v1/audit. *audit.Log satisfies it.
type AuditLog interface {
	Append(audit.Record) error
	Read(audit.Filter) (audit.Result, error)
}

// Option configures NewHandler.
type Option func(*handler)

// WithAudit enables the /v1/audit routes. Without it they answer 501.
func WithAudit(a AuditLog) Option { return func(h *handler) { h.audit = a } }

// WithSubmitValidator vets every submitted job spec after the request has been
// fully decoded and validated. A non-nil error answers 400 with its text, so
// it must not carry details the caller should not see.
func WithSubmitValidator(v func(ctx context.Context, spec job.RunSpec) error) Option {
	return func(h *handler) { h.validateSpec = v }
}

// WithLedger adds the task ledger summary to GET /v1/jobs/{id}. summary returns
// nil for a job without a ledger.
func WithLedger(summary func(jobID string) *ledger.Summary) Option {
	return func(h *handler) { h.ledger = summary }
}

// NotificationsFunc returns the user's notifications, oldest first: the last
// limit of them when newest is set, else the first limit with an id above after.
// (*job.Store).Notifications is one.
type NotificationsFunc func(ctx context.Context, after int64, newest bool, limit int) ([]job.Event, error)

// WithNotifications enables GET /v1/notifications on the admin socket. Without it
// the route answers 501. The job socket never has the route.
func WithNotifications(f NotificationsFunc) Option {
	return func(h *handler) { h.notifications = f }
}

type handler struct {
	notifications NotificationsFunc
	ledger        func(jobID string) *ledger.Summary
	validateSpec  func(ctx context.Context, spec job.RunSpec) error
	b             Backend
	logs          LogsFunc
	version       string
	audit         AuditLog

	accounts  Accounts
	acctAudit AccountAuditor
	log       *slog.Logger
	js        *jobSocket // set on the job socket's handler only
}

// NewHandler returns the /v1 API. logs may be nil (the logs route then answers
// 501), and so may the audit log (see WithAudit).
func NewHandler(b Backend, logs LogsFunc, version string, opts ...Option) http.Handler {
	h := &handler{b: b, logs: logs, version: version, log: slog.New(slog.DiscardHandler)}
	for _, o := range opts {
		o(h)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", h.health)
	mux.HandleFunc("POST /v1/jobs", h.submit)
	mux.HandleFunc("GET /v1/jobs", h.list)
	mux.HandleFunc("GET /v1/jobs/{id}", h.get)
	mux.HandleFunc("GET /v1/jobs/{id}/events", h.events)
	mux.HandleFunc("GET /v1/jobs/{id}/tree", h.tree)
	mux.HandleFunc("GET /v1/jobs/{id}/logs", h.jobLogs)
	mux.HandleFunc("POST /v1/jobs/{id}/pause", h.action(func(ctx context.Context, id, reason string) error { return b.Pause(ctx, id, reason) }))
	mux.HandleFunc("POST /v1/jobs/{id}/resume", h.action(func(ctx context.Context, id, _ string) error { return b.Resume(ctx, id) }))
	mux.HandleFunc("POST /v1/jobs/{id}/kill", h.action(func(ctx context.Context, id, reason string) error {
		return b.Cancel(ctx, id, orReason(reason, "killed by user"))
	}))
	mux.HandleFunc("POST /v1/jobs/{id}/retry", h.action(func(ctx context.Context, id, _ string) error { return b.Retry(ctx, id) }))
	// The mutating account routes are audited (accounts_audit.go).
	mux.HandleFunc("POST /v1/jobs/{id}/switch", h.audited(h.switchJob))
	mux.HandleFunc("GET /v1/accounts", h.listAccounts)
	mux.HandleFunc("POST /v1/accounts/{name}/drain", h.audited(h.accountAction(func(ctx context.Context, n string) error { return h.accounts.Drain(ctx, n) })))
	mux.HandleFunc("POST /v1/accounts/{name}/undrain", h.audited(h.accountAction(func(ctx context.Context, n string) error { return h.accounts.Undrain(ctx, n) })))
	mux.HandleFunc("POST /v1/accounts/{name}/unlimit", h.audited(h.accountAction(func(ctx context.Context, n string) error { return h.accounts.Unlimit(ctx, n) })))
	mux.HandleFunc("POST /v1/accounts/{name}/relogin-done", h.audited(h.accountAction(func(ctx context.Context, n string) error { return h.accounts.ReloginDone(ctx, n) })))
	mux.HandleFunc("POST /v1/accounts/{name}/refresh", h.audited(h.accountAction(func(ctx context.Context, n string) error { return h.accounts.Refresh(ctx, n) })))
	mux.HandleFunc("POST /v1/accounts/{name}/expires", h.audited(h.setExpires))
	mux.HandleFunc("GET /v1/policy/test", h.policyTest)
	mux.HandleFunc("GET /v1/notifications", h.listNotifications)
	mux.HandleFunc("POST /v1/audit", h.auditAppend)
	mux.HandleFunc("GET /v1/audit", h.auditList)
	return jsonErrors(mux)
}

func orReason(r, def string) string {
	if r == "" {
		return def
	}
	return r
}

// jsonErrors turns the mux's own plain-text 404 and 405 into JSON errors.
func jsonErrors(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd, pattern := mux.Handler(r)
		if pattern != "" {
			mux.ServeHTTP(w, r) // not hd: only the mux fills in the path values
			return
		}
		probe := &statusProbe{h: http.Header{}}
		hd.ServeHTTP(probe, r)
		if allow := probe.h.Get("Allow"); allow != "" {
			w.Header().Set("Allow", allow)
		}
		msg := "no such route"
		if probe.code == http.StatusMethodNotAllowed {
			msg = "method not allowed"
		}
		writeJSON(w, probe.code, Error{Error: msg})
	})
}

type statusProbe struct {
	h    http.Header
	code int
}

func (p *statusProbe) Header() http.Header         { return p.h }
func (p *statusProbe) Write(b []byte) (int, error) { return len(b), nil }
func (p *statusProbe) WriteHeader(c int)           { p.code = c }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, format string, a ...any) {
	writeJSON(w, code, Error{Error: fmt.Sprintf(format, a...)})
}

// fail maps a backend error to a status.
func fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, job.ErrNotFound):
		writeErr(w, http.StatusNotFound, "%v", err)
	case errors.Is(err, supervisor.ErrInvalidState), errors.Is(err, supervisor.ErrExists):
		writeErr(w, http.StatusConflict, "%v", err)
	default:
		writeErr(w, http.StatusInternalServerError, "%v", err)
	}
}

// decode reads a JSON body (cap 1 MiB, unknown fields rejected). An empty body
// is accepted when optional is set. It writes the error response itself.
func decode(w http.ResponseWriter, r *http.Request, v any, optional bool) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		switch {
		case errors.Is(err, io.EOF) && optional:
			return true
		case errors.As(err, &tooBig):
			writeErr(w, http.StatusRequestEntityTooLarge, "request body exceeds %d bytes", maxBody)
		default:
			writeErr(w, http.StatusBadRequest, "invalid JSON body: %v", err)
		}
		return false
	}
	// More() is not enough: it reports false before a stray "}" or "]". The only
	// thing allowed after the value is the end of the body.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: trailing data")
		return false
	}
	return true
}

func (h *handler) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, Health{Version: h.version})
}

func parseDur(field, s string) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s: %q is not a valid positive duration (e.g. 30m, 4h)", field, s)
	}
	return d, nil
}

func newID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "job-" + hex.EncodeToString(b[:]), nil
}

func (h *handler) submit(w http.ResponseWriter, r *http.Request) {
	var req SubmitRequest
	if !decode(w, r, &req, false) {
		return
	}
	h.submitReq(w, r, &req)
}

// submitReq validates a decoded request and submits it. The job socket's child
// submit (jobsocket.go) rewrites the request and ends here too, so both doors
// share every check.
func (h *handler) submitReq(w http.ResponseWriter, r *http.Request, req *SubmitRequest) {
	if req.ID == "" {
		id, err := newID()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "generate id: %v", err)
			return
		}
		req.ID = id
	}
	if !idRe.MatchString(req.ID) {
		writeErr(w, http.StatusBadRequest, "id must match [A-Za-z0-9._-]{1,64}")
		return
	}
	if req.ParentID != "" && !idRe.MatchString(req.ParentID) {
		writeErr(w, http.StatusBadRequest, "parent_id must match [A-Za-z0-9._-]{1,64}")
		return
	}
	if req.Spec.Dir == "" || !filepath.IsAbs(req.Spec.Dir) {
		writeErr(w, http.StatusBadRequest, "spec.dir must be an absolute path")
		return
	}
	if req.Spec.Prompt == "" && req.Session == "" {
		writeErr(w, http.StatusBadRequest, "spec.prompt is required for a new session")
		return
	}
	var d [3]time.Duration
	for i, f := range []struct{ name, val string }{
		{"expected_duration", req.ExpectedDuration}, {"max_runtime", req.MaxRuntime}, {"stall_after", req.StallAfter},
	} {
		v, err := parseDur(f.name, f.val)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "%v", err)
			return
		}
		d[i] = v
	}
	if h.validateSpec != nil {
		if err := h.validateSpec(r.Context(), req.Spec); err != nil {
			writeErr(w, http.StatusBadRequest, "%v", err)
			return
		}
	}
	j, err := h.b.SubmitWithSpec(r.Context(), supervisor.Spec{
		ID: req.ID, ParentID: req.ParentID, Project: req.Project, Session: req.Session, Account: req.Account,
		ExpectedDuration: d[0], MaxRuntime: d[1], StallAfter: d[2],
	}, req.Spec)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, viewOf(j))
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	var states []job.State
	for _, s := range r.URL.Query()["state"] {
		if !allStates[job.State(s)] {
			writeErr(w, http.StatusBadRequest, "unknown state %q", s)
			return
		}
		states = append(states, job.State(s))
	}
	jobs, err := h.b.List(r.Context(), states...)
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]JobView, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, viewOf(j))
	}
	writeJSON(w, http.StatusOK, out)
}

// jobID extracts and validates the {id} path value.
func jobID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !idRe.MatchString(id) {
		writeErr(w, http.StatusBadRequest, "invalid job id")
		return "", false
	}
	return id, true
}

func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	id, ok := jobID(w, r)
	if !ok {
		return
	}
	j, err := h.b.Get(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	v := viewOf(j)
	// TODO(job socket): the ledger holds file lists and command heads. When this route
	// is served on the job socket, enforce ADR-0014 §6 (caller's own job and its
	// descendants only) before attaching it, and add a test with a second job's identity.
	if h.ledger != nil {
		v.Ledger = h.ledger(id)
	}
	writeJSON(w, http.StatusOK, v)
}

// events is GET /v1/jobs/{id}/events. "after" (an event id) and "kind" filter
// the timeline; a filtered answer holds the first MaxEventsFiltered matches, and
// the MoreEventsHeader header counts those left out.
func (h *handler) events(w http.ResponseWriter, r *http.Request) {
	id, ok := jobID(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	after, ok := queryID(w, q, "after")
	if !ok {
		return
	}
	kind := q.Get("kind")
	if q.Has("kind") && !kindRe.MatchString(kind) {
		writeErr(w, http.StatusBadRequest, "kind must match %s", kindRe)
		return
	}
	filtered := q.Has("after") || q.Has("kind")
	if _, err := h.b.Get(r.Context(), id); err != nil {
		fail(w, err)
		return
	}
	evs, err := h.b.Events(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]EventView, 0, len(evs))
	more := 0
	for _, e := range evs {
		switch {
		case filtered && (e.ID <= after || (kind != "" && e.Kind != kind)):
		case filtered && len(out) >= MaxEventsFiltered:
			more++
		default:
			out = append(out, eventView(e))
		}
	}
	if more > 0 {
		w.Header().Set(MoreEventsHeader, strconv.Itoa(more))
	}
	writeJSON(w, http.StatusOK, out)
}

// queryID reads an optional event id from the query; absent is 0. It writes the
// error response itself.
func queryID(w http.ResponseWriter, q url.Values, name string) (int64, bool) {
	if !q.Has(name) {
		return 0, true
	}
	n, err := strconv.ParseInt(q.Get(name), 10, 64)
	if err != nil || n < 0 {
		writeErr(w, http.StatusBadRequest, "%s must be a non-negative event id", name)
		return 0, false
	}
	return n, true
}

// listNotifications is GET /v1/notifications (admin socket only). Without
// "after" it answers the newest "limit" notifications.
func (h *handler) listNotifications(w http.ResponseWriter, r *http.Request) {
	if h.notifications == nil {
		writeErr(w, http.StatusNotImplemented, "notifications are not available")
		return
	}
	q := r.URL.Query()
	after, ok := queryID(w, q, "after")
	if !ok {
		return
	}
	limit := DefaultNotifications
	if q.Has("limit") {
		n, err := strconv.Atoi(q.Get("limit"))
		if err != nil || n < 1 {
			writeErr(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, MaxNotifications)
	}
	evs, err := h.notifications(r.Context(), after, !q.Has("after"), limit)
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]EventView, 0, len(evs))
	for _, e := range evs {
		out = append(out, eventView(e))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) tree(w http.ResponseWriter, r *http.Request) {
	id, ok := jobID(w, r)
	if !ok {
		return
	}
	root, err := h.b.Get(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	seen := map[string]bool{}
	node, err := h.build(r.Context(), root, seen, 0)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, node)
}

func (h *handler) build(ctx context.Context, j *job.Job, seen map[string]bool, depth int) (TreeNode, error) {
	n := TreeNode{Job: viewOf(j)}
	seen[j.ID] = true
	if depth >= maxTreeDepth {
		return n, nil
	}
	kids, err := h.b.Children(ctx, j.ID)
	if err != nil {
		return n, err
	}
	for _, k := range kids {
		if seen[k.ID] { // a parent cycle in bad data must not loop forever
			continue
		}
		c, err := h.build(ctx, k, seen, depth+1)
		if err != nil {
			return n, err
		}
		n.Children = append(n.Children, c)
	}
	return n, nil
}

func (h *handler) jobLogs(w http.ResponseWriter, r *http.Request) {
	id, ok := jobID(w, r)
	if !ok {
		return
	}
	lines := defaultLogLine
	if v := r.URL.Query().Get("lines"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeErr(w, http.StatusBadRequest, "lines must be a positive integer")
			return
		}
		lines = min(n, maxLogLines)
	}
	if _, err := h.b.Get(r.Context(), id); err != nil {
		fail(w, err)
		return
	}
	if h.logs == nil {
		writeErr(w, http.StatusNotImplemented, "logs are not available")
		return
	}
	text, err := h.logs(r.Context(), id, lines)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, text)
}

// action builds a handler for pause, resume, kill and retry: it answers with
// the job's new state.
func (h *handler) action(do func(ctx context.Context, id, reason string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := jobID(w, r)
		if !ok {
			return
		}
		var req ActionRequest
		if !decode(w, r, &req, true) {
			return
		}
		if err := do(r.Context(), id, req.Reason); err != nil {
			fail(w, err)
			return
		}
		j, err := h.b.Get(r.Context(), id)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, viewOf(j))
	}
}
