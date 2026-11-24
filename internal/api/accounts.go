package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/swapos-dev/swapos/internal/account"
	"github.com/swapos-dev/swapos/internal/job"
)

// accountNameRe is the account name rule of accounts.yaml.
var accountNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Errors an Accounts implementation returns; the handlers map them to statuses.
var (
	// ErrUnknownAccount: no such account in accounts.yaml (404).
	ErrUnknownAccount = errors.New("unknown account")
	// ErrInvalid: the input is not acceptable (400). Wrap it with detail.
	ErrInvalid = errors.New("invalid input")
	// ErrConflict: the request cannot be done now, e.g. a poll is in flight (409).
	ErrConflict = errors.New("conflict")
	// ErrUnavailable: the daemon cannot do this in its current setup (501).
	ErrUnavailable = errors.New("not available")
	// ErrUpstream: a usage source failed (502). The message must hold an error
	// class only, never text from the source.
	ErrUpstream = errors.New("upstream failure")
)

// internalErrorText is all a client sees of an error the daemon did not expect;
// the detail goes to the daemon log.
const internalErrorText = "internal error"

// RetryError is "try again after After": an answer of 429 with Retry-After.
type RetryError struct {
	After time.Duration
	Msg   string
}

func (e *RetryError) Error() string { return e.Msg }

// Accounts is the account pool as the handlers see it. swaposd implements it
// over its pool; without one (static account mode) the routes answer 501.
type Accounts interface {
	// Accounts returns the account table.
	Accounts(ctx context.Context) ([]AccountView, error)
	Drain(ctx context.Context, name string) error
	Undrain(ctx context.Context, name string) error
	// Unlimit drops the account's limit hold (a limit event that is not real).
	Unlimit(ctx context.Context, name string) error
	// ReloginDone clears the account's relogin_required mark by hand (the
	// operator signed in again; it also clears by itself when the credentials
	// change).
	ReloginDone(ctx context.Context, name string) error
	// Refresh polls the account's usage now; a *RetryError when blocked.
	Refresh(ctx context.Context, name string) error
	// SetExpires sets expires_at (date or RFC 3339); "" or "none" clears it.
	SetExpires(ctx context.Context, name, expiresAt string) error
	// Prefer asks that the job's next start or resume uses the account (or the
	// strategy chain). Both empty clears it.
	Prefer(ctx context.Context, jobID, account, strategy string) error
	PolicyTest(ctx context.Context, q PolicyQuery) (PolicyTestResponse, error)
}

// WithAccounts enables the /v1/accounts, /v1/policy/test and
// /v1/jobs/{id}/switch routes. Without it they answer 501.
func WithAccounts(a Accounts) Option { return func(h *handler) { h.accounts = a } }

const noPoolMessage = "no account pool: swaposd runs with the static account of its config; set accounts_file to use accounts.yaml"

func (h *handler) pool(w http.ResponseWriter) bool {
	if h.accounts == nil {
		writeErr(w, http.StatusNotImplemented, "%s", noPoolMessage)
		return false
	}
	return true
}

// failAccount maps an Accounts error to a status. Only errors the Accounts
// implementation marked (the kinds above) show their text; anything else is
// "internal error" to the client and goes to the daemon log in full.
func (h *handler) failAccount(w http.ResponseWriter, err error) {
	var re *RetryError
	switch {
	case errors.As(err, &re):
		secs := int64((re.After + time.Second - 1) / time.Second)
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
		writeJSON(w, http.StatusTooManyRequests, Error{Error: re.Msg, RetryAfter: secs})
	case errors.Is(err, ErrUnknownAccount):
		writeErr(w, http.StatusNotFound, "%v", err)
	case errors.Is(err, ErrInvalid):
		writeErr(w, http.StatusBadRequest, "%v", err)
	case errors.Is(err, ErrConflict):
		writeErr(w, http.StatusConflict, "%v", err)
	case errors.Is(err, ErrUnavailable):
		writeErr(w, http.StatusNotImplemented, "%v", err)
	case errors.Is(err, ErrUpstream):
		writeErr(w, http.StatusBadGateway, "%v", err)
	default:
		h.log.Error("account route failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "%s", internalErrorText)
	}
}

func accountName(w http.ResponseWriter, r *http.Request) (string, bool) {
	n := r.PathValue("name")
	if !accountNameRe.MatchString(n) {
		writeErr(w, http.StatusBadRequest, "invalid account name")
		return "", false
	}
	return n, true
}

func (h *handler) listAccounts(w http.ResponseWriter, r *http.Request) {
	if !h.pool(w) {
		return
	}
	rows, err := h.accounts.Accounts(r.Context())
	if err != nil {
		h.failAccount(w, err)
		return
	}
	if rows == nil {
		rows = []AccountView{}
	}
	writeJSON(w, http.StatusOK, rows)
}

// accountAction builds the handlers of drain, undrain and refresh; they answer
// with the account's new row.
func (h *handler) accountAction(do func(ctx context.Context, name string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name, ok := accountName(w, r)
		if !ok || !h.pool(w) {
			return
		}
		if err := do(r.Context(), name); err != nil {
			h.failAccount(w, err)
			return
		}
		h.writeAccount(w, r.Context(), name)
	}
}

func (h *handler) writeAccount(w http.ResponseWriter, ctx context.Context, name string) {
	rows, err := h.accounts.Accounts(ctx)
	if err != nil {
		h.failAccount(w, err)
		return
	}
	for _, v := range rows {
		if v.Name == name {
			writeJSON(w, http.StatusOK, v)
			return
		}
	}
	writeErr(w, http.StatusNotFound, "%v: %q", ErrUnknownAccount, name)
}

func (h *handler) setExpires(w http.ResponseWriter, r *http.Request) {
	name, ok := accountName(w, r)
	if !ok || !h.pool(w) {
		return
	}
	var req ExpiresRequest
	if !decode(w, r, &req, false) {
		return
	}
	if err := h.accounts.SetExpires(r.Context(), name, req.ExpiresAt); err != nil {
		h.failAccount(w, err)
		return
	}
	h.writeAccount(w, r.Context(), name)
}

func (h *handler) switchJob(w http.ResponseWriter, r *http.Request) {
	id, ok := jobID(w, r)
	if !ok {
		return
	}
	var req SwitchRequest
	if !decode(w, r, &req, true) {
		return
	}
	if req.Account != "" && !accountNameRe.MatchString(req.Account) {
		writeErr(w, http.StatusBadRequest, "invalid account name")
		return
	}
	if !h.pool(w) {
		return
	}
	if note := auditNoteFrom(r.Context()); note != nil {
		note.detail = fmt.Sprintf("account=%q strategy=%q", req.Account, req.Strategy)
	}
	j, err := h.b.Get(r.Context(), id)
	if errors.Is(err, job.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "%v", err)
		return
	}
	if err != nil {
		h.failAccount(w, err)
		return
	}
	if j.State.Terminal() {
		writeErr(w, http.StatusConflict, "job %s is %s: nothing to switch", id, j.State)
		return
	}
	if err := h.accounts.Prefer(r.Context(), id, req.Account, req.Strategy); err != nil {
		h.failAccount(w, err)
		return
	}
	writeJSON(w, http.StatusOK, SwitchResponse{Job: viewOf(j), Account: req.Account, Strategy: req.Strategy,
		Applies: "at the job's next start or resume; a running process is not interrupted"})
}

func (h *handler) policyTest(w http.ResponseWriter, r *http.Request) {
	if !h.pool(w) {
		return
	}
	q := PolicyQuery{Project: r.URL.Query().Get("project"), Model: r.URL.Query().Get("model")}
	if q.Project != "" && !filepath.IsAbs(q.Project) {
		writeErr(w, http.StatusBadRequest, "project must be an absolute path")
		return
	}
	if v := r.URL.Query().Get("long"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "long must be true or false")
			return
		}
		q.Long = b
	}
	res, err := h.accounts.PolicyTest(r.Context(), q)
	if err != nil {
		h.failAccount(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// NewPolicyTest turns an engine decision and its per-account lines into the
// API shape. The CLI uses it for the offline dry run too.
func NewPolicyTest(q PolicyQuery, d account.Decision, lines []account.Line) PolicyTestResponse {
	out := PolicyTestResponse{Project: q.Project, Model: q.Model, Long: q.Long,
		Picked: d.Account, Wait: d.Wait, Until: d.Until, Reason: d.Reason, Chain: d.Chain}
	for _, l := range lines {
		pa := PolicyAccount{Account: l.Account, Eligible: l.Eligible, Picked: l.Picked, Reasons: l.Reasons}
		if l.Trigger.Leave {
			pa.Trigger = string(l.Trigger.Trigger)
			pa.TriggerReason = l.Trigger.Reason
			pa.TriggerHard = l.Trigger.Hard
		}
		for _, s := range l.Scores {
			pa.Scores = append(pa.Scores, PolicyScore{Strategy: s.Strategy, Value: s.Value, Known: s.Known, Note: s.Note})
		}
		out.Accounts = append(out.Accounts, pa)
	}
	return out
}

// String is a one-line summary of the decision, for logs and the CLI.
func (r PolicyTestResponse) String() string {
	if r.Wait {
		return "wait: " + r.Reason
	}
	return fmt.Sprintf("%s (%s)", r.Picked, strings.TrimSpace(r.Reason))
}
