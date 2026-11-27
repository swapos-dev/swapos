package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/clock"
	"github.com/swapos-dev/swapos/internal/job"
	"github.com/swapos-dev/swapos/internal/supervisor"
)

// The job socket (ADR-0014 §6): the same handlers as the admin socket, behind a
// small route table that is decided by who the caller is. The caller is a job
// (CallerFrom), never a uid.

// Child submit limits of ADR-0014 §6.
const (
	// MaxChildDepth: the depth of a job is its number of ancestors, so a job
	// without a parent is at depth 0 and its children at depth 1.
	MaxChildDepth        = 4
	MaxOpenChildren      = 16 // non-final children of one job
	MaxTreeJobs          = 64 // jobs below one root, final ones included
	MaxSubmitsPerMinute  = 10 // per tree
	childRateWindow      = time.Minute
	maxAncestorWalk      = 64
	errNotOnJobSocket    = "not allowed on the job socket"
	errNoCallerJob       = "the caller is not a job"
	errNeedsPidfd        = "submitting and killing jobs needs Linux >= 6.5 (SO_PEERPIDFD): this kernel cannot identify the caller exactly"
	maxKillReason        = 512
	maxJobAuditBody      = 128 << 10
	maxChildExtraEnvKeys = 256
)

// SpecReader gives the stored run spec of a job and the working directory the
// daemon recorded when it started. *job.Store has both, so what Combine returns
// does.
type SpecReader interface {
	Spec(ctx context.Context, id string) (job.RunSpec, error)
	Workdir(ctx context.Context, id string) (job.Workdir, error)
}

// JobSocketConfig is what NewJobHandler needs besides the Backend.
type JobSocketConfig struct {
	// Cgroups says callers can be identified. Without it the socket serves only
	// health and audit (the records are marked unverified and carry no job id),
	// and a child submit is impossible.
	Cgroups bool
	// DefaultMaxRuntime is the supervisor's max_runtime for jobs that have none of
	// their own; a child may not exceed its parent's effective value.
	DefaultMaxRuntime time.Duration
	// Clock drives the submit rate limit; nil means the wall clock.
	Clock clock.Clock
	// DefaultStallAfter is the supervisor's stall_after for jobs without their own.
	DefaultStallAfter time.Duration
}

// NewJobHandler returns the API of the job socket. opts are the same options
// as NewHandler's (WithAudit, WithSubmitValidator, WithLogger); the account
// options are accepted and unused, since no account route exists here.
func NewJobHandler(b Backend, version string, jc JobSocketConfig, opts ...Option) http.Handler {
	h := &handler{b: b, version: version, log: slog.New(slog.DiscardHandler)}
	for _, o := range opts {
		o(h)
	}
	h.js = &jobSocket{
		cfg: jc,
		lim: &rateLimiter{clk: orClock(jc.Clock), max: MaxSubmitsPerMinute, win: childRateWindow, hits: map[string][]time.Time{}},
	}
	h.js.specs, _ = b.(SpecReader)
	h.js.audit = &auditQuota{clk: orClock(jc.Clock), jobs: map[string]*auditBucket{}}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/health", h.health)
	mux.HandleFunc("POST /v1/audit", h.needAuditCaller(func(w http.ResponseWriter, r *http.Request) {
		c := CallerFrom(r.Context())
		key := auditKey(r.Context(), c)
		if msg, wait := h.js.audit.admit(key); msg != "" {
			secs := max(int64((wait+time.Second-1)/time.Second), 1)
			w.Header().Set("Retry-After", fmt.Sprint(secs))
			writeJSON(w, http.StatusTooManyRequests, Error{Error: msg, RetryAfter: secs})
			return
		}
		cr := &countingBody{ReadCloser: http.MaxBytesReader(w, r.Body, maxJobAuditBody)}
		r.Body = cr
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		now := orClock(h.js.cfg.Clock).Now()
		var stored audit.Record
		h.appendAudit(sw, r, func(rec *audit.Record) {
			// The record's job comes from the caller's cgroup, never from the body.
			// Without cgroups nothing says who sent it, and a weak caller (pidfd_open
			// before Linux 6.5) may be attributed to the wrong job by a reused pid:
			// both are marked unverified. The time is ours; the job's own stays as
			// client_time.
			rec.JobID, rec.Unverified = c.Job, c.Job == "" || c.Weak
			rec.ClientTime, rec.Time = rec.Time, now
			stored = *rec
		})
		// Charge what is stored (the re-encoded line, which can be larger than the
		// body), or the bytes read when nothing was stored.
		n := cr.n
		if sw.code == http.StatusNoContent {
			if b, err := json.Marshal(stored); err == nil {
				n = int64(len(b)) + 1
			}
		}
		h.js.audit.add(key, n)
	}))
	mux.HandleFunc("GET /v1/jobs/{id}", h.ownTree(false, h.get))
	mux.HandleFunc("GET /v1/jobs/{id}/events", h.ownTree(false, h.events))
	mux.HandleFunc("GET /v1/jobs/{id}/tree", h.ownTree(false, h.tree))
	mux.HandleFunc("POST /v1/jobs", h.needJob(h.needExact(h.submitChild)))
	mux.HandleFunc("POST /v1/jobs/{id}/kill", h.needJob(h.needExact(h.ownTree(true, h.action(func(ctx context.Context, id, reason string) error {
		reason = audit.Truncate(reason, maxKillReason-len("…")) // at most maxKillReason bytes with the "…"
		caller := CallerFrom(ctx).Job
		return b.Cancel(supervisor.WithActor(ctx, caller), id, orReason(reason, "killed by job "+caller))
	})))))
	// Everything else, whatever the method: accounts, list, retry, switch,
	// pause/resume, logs, audit read, policy test, unknown paths.
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeErr(w, http.StatusForbidden, errNotOnJobSocket)
	})
	return mux
}

type jobSocket struct {
	cfg   JobSocketConfig
	specs SpecReader
	lim   *rateLimiter
	// submitMu makes "count the children, then submit" one step, so concurrent
	// submits cannot pass the same limit together.
	submitMu sync.Mutex
	audit    *auditQuota
}

func orClock(c clock.Clock) clock.Clock {
	if c == nil {
		return clock.Real{}
	}
	return c
}

// needJob lets only a caller that is in a job's cgroup through.
func (h *handler) needJob(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if CallerFrom(r.Context()).Job == "" {
			writeErr(w, http.StatusForbidden, errNoCallerJob)
			return
		}
		next(w, r)
	}
}

// needExact refuses a caller that was identified without SO_PEERPIDFD: on
// Linux before 6.5 the pid could have been reused between the connect and the
// pidfd_open, so such a caller may read its own tree but not act (ADR-0014 §6).
func (h *handler) needExact(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if CallerFrom(r.Context()).Weak {
			writeErr(w, http.StatusForbidden, errNeedsPidfd)
			return
		}
		next(w, r)
	}
}

// needAuditCaller: with cgroups the caller must be a job; without, anyone who
// reached the socket may write audit records.
func (h *handler) needAuditCaller(next http.HandlerFunc) http.HandlerFunc {
	if !h.js.cfg.Cgroups {
		return next
	}
	return h.needJob(next)
}

// ownTree lets a request through when its {id} is the caller's job or one of its
// descendants (only descendants when strict). Everything else is a 404, the same
// answer as for a job that does not exist, so ids cannot be probed.
func (h *handler) ownTree(strict bool, next http.HandlerFunc) http.HandlerFunc {
	return h.needJob(func(w http.ResponseWriter, r *http.Request) {
		id, ok := jobID(w, r)
		if !ok {
			return
		}
		if !h.inCallersTree(r.Context(), CallerFrom(r.Context()).Job, id, strict) {
			writeErr(w, http.StatusNotFound, "%v", job.ErrNotFound)
			return
		}
		next(w, r)
	})
}

// chain returns id and its ancestors, nearest first, ending at the root of its
// tree. It stops on a cycle or after maxAncestorWalk hops (bad data), with an
// error.
func (h *handler) chain(ctx context.Context, id string) ([]string, error) {
	var out []string
	for cur := id; cur != ""; {
		if len(out) >= maxAncestorWalk || slices.Contains(out, cur) {
			return nil, errors.New("job parent chain is cyclic or too deep")
		}
		j, err := h.b.Get(ctx, cur)
		if err != nil {
			return nil, err
		}
		out = append(out, j.ID)
		cur = j.ParentID
	}
	return out, nil
}

// inCallersTree reports whether target is caller or below it (below only, when
// strict). Unknown jobs and any error are "no".
func (h *handler) inCallersTree(ctx context.Context, caller, target string, strict bool) bool {
	if strict && caller == target {
		return false
	}
	ch, err := h.chain(ctx, target)
	if err != nil {
		return false
	}
	return slices.Contains(ch, caller)
}

// submitChild is POST /v1/jobs on the job socket.
func (h *handler) submitChild(w http.ResponseWriter, r *http.Request) {
	js, ctx := h.js, r.Context()
	caller := CallerFrom(ctx).Job
	if js.specs == nil {
		writeErr(w, http.StatusNotImplemented, "child jobs are not available")
		return
	}
	// Chain of the caller: the root of the tree is its last element.
	ch, err := h.chain(ctx, caller)
	if err != nil {
		writeErr(w, http.StatusForbidden, errNoCallerJob)
		return
	}
	root := ch[len(ch)-1]
	if ok, wait := js.lim.allow(root); !ok {
		secs := int64((wait + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", fmt.Sprint(secs))
		writeJSON(w, http.StatusTooManyRequests, Error{
			Error:      fmt.Sprintf("at most %d jobs per minute may be submitted from one job tree", MaxSubmitsPerMinute),
			RetryAfter: secs,
		})
		return
	}
	var req SubmitRequest
	if !decode(w, r, &req, false) {
		return
	}
	js.submitMu.Lock()
	defer js.submitMu.Unlock()
	if msg, code := h.childRules(ctx, caller, ch, &req); code != 0 {
		writeErr(w, code, "%s", msg)
		return
	}
	h.submitReq(w, r, &req)
}

// childRules checks req against the ADR-0014 §6 limits and rewrites it so that
// the child inherits from, and never exceeds, its parent (the caller). It
// returns an error message and status, or code 0 when req may go on.
func (h *handler) childRules(ctx context.Context, parentID string, chain []string, req *SubmitRequest) (string, int) {
	js := h.js
	parent, err := h.b.Get(ctx, parentID)
	if err != nil {
		return errNoCallerJob, http.StatusForbidden
	}
	if parent.State.Terminal() {
		return "the calling job is finished and cannot start jobs", http.StatusForbidden
	}
	// Cancel does not cascade: a job that still runs below a stopped one must not
	// grow the tree.
	for _, id := range chain[1:] {
		a, err := h.b.Get(ctx, id)
		if err != nil {
			return "cannot check the ancestors of the calling job", http.StatusInternalServerError
		}
		if a.State == job.Cancelled || a.State == job.Failed {
			return "an ancestor of the calling job is cancelled or failed", http.StatusConflict
		}
	}
	pspec, err := js.specs.Spec(ctx, parentID)
	if err != nil {
		return errNoCallerJob, http.StatusForbidden
	}

	if req.ID != "" {
		return "id is assigned by the daemon for a child job", http.StatusBadRequest
	}
	if req.Session != "" {
		return "a child job cannot resume a session", http.StatusBadRequest
	}
	if req.ParentID != "" && req.ParentID != parentID {
		return "parent_id must be empty or the calling job", http.StatusBadRequest
	}
	req.ParentID = parentID
	if req.Account != "" && req.Account != parent.Account {
		return "a child job runs on its parent's account", http.StatusBadRequest
	}
	req.Account = parent.Account
	if req.Project != "" && req.Project != parent.Project {
		return "a child job belongs to its parent's project", http.StatusBadRequest
	}
	req.Project = parent.Project

	// Counts.
	if len(chain) > MaxChildDepth { // chain includes the caller itself: depth(child) = len(chain)
		return fmt.Sprintf("jobs may be nested at most %d levels deep", MaxChildDepth), http.StatusConflict
	}
	kids, err := h.b.Children(ctx, parentID)
	if err != nil {
		return "cannot count the calling job's children", http.StatusInternalServerError
	}
	open := 0
	for _, k := range kids {
		if !k.State.Terminal() {
			open++
		}
	}
	if open >= MaxOpenChildren {
		return fmt.Sprintf("a job may have at most %d unfinished children", MaxOpenChildren), http.StatusConflict
	}
	n, err := h.treeSize(ctx, chain[len(chain)-1], MaxTreeJobs)
	if err != nil {
		return "cannot count the job tree", http.StatusInternalServerError
	}
	if n >= MaxTreeJobs {
		return fmt.Sprintf("a job tree may hold at most %d jobs below its root", MaxTreeJobs), http.StatusConflict
	}

	// Run time: never above the parent's (an unset parent runs under the default).
	limit := parent.MaxRuntime
	if limit == 0 {
		limit = js.cfg.DefaultMaxRuntime
	}
	mr, err := parseDur("max_runtime", req.MaxRuntime)
	if err != nil {
		return err.Error(), http.StatusBadRequest
	}
	if limit > 0 {
		if mr > limit {
			return "max_runtime must not exceed the calling job's (" + limit.String() + ")", http.StatusBadRequest
		}
		if mr == 0 {
			req.MaxRuntime = limit.String()
		}
	}

	// Environment (ADR-0014 §3).
	if len(req.Spec.ExtraEnv) > maxChildExtraEnvKeys {
		return "too many extra_env entries", http.StatusBadRequest
	}
	if msg := checkChildEnv(req.Spec.ExtraEnv, pspec.ExtraEnv); msg != "" {
		return msg, http.StatusBadRequest
	}
	req.Spec.InsideParent = true // re-checked at every start of the child

	// Watchdogs: a child may not switch off its stall watchdog or promise more
	// than its parent does.
	stallLimit := parent.StallAfter
	if stallLimit == 0 {
		stallLimit = js.cfg.DefaultStallAfter
	}
	sa, err := parseDur("stall_after", req.StallAfter)
	if err != nil {
		return err.Error(), http.StatusBadRequest
	}
	if stallLimit > 0 {
		if sa > stallLimit {
			return "stall_after must not exceed the calling job's (" + stallLimit.String() + ")", http.StatusBadRequest
		}
		if sa == 0 {
			req.StallAfter = stallLimit.String()
		}
	}
	ed, err := parseDur("expected_duration", req.ExpectedDuration)
	if err != nil {
		return err.Error(), http.StatusBadRequest
	}
	edLimit := parent.ExpectedDuration
	if edLimit == 0 { // unknown for the parent: no more than the child's own runtime limit
		if edLimit = mr; edLimit == 0 {
			edLimit = limit
		}
	}
	if edLimit > 0 && ed > edLimit {
		return "expected_duration must not exceed the calling job's (" + edLimit.String() + ")", http.StatusBadRequest
	}

	// Tools: a child gets the parent's tool list, or a part of it. A parent
	// without a list has nothing pre-approved, so its child gets nothing either.
	if len(pspec.AllowedTools) == 0 {
		if len(req.Spec.AllowedTools) > 0 {
			return "allowed_tools must be empty: the calling job has none", http.StatusBadRequest
		}
	} else {
		if len(req.Spec.AllowedTools) == 0 {
			req.Spec.AllowedTools = slices.Clone(pspec.AllowedTools)
		}
		for _, t := range req.Spec.AllowedTools {
			if !slices.Contains(pspec.AllowedTools, t) {
				return "allowed_tools must be a subset of the calling job's", http.StatusBadRequest
			}
		}
	}

	// cgroup limits: not above the parent's; unset means the parent's.
	if msg := capLimits(&req.Spec, pspec); msg != "" {
		return msg, http.StatusBadRequest
	}

	// Working directory: inside the parent's, on resolved paths. The resolved
	// path replaces the given one, so a symlink swapped later changes nothing.
	// The base is the directory the daemon recorded when the parent started
	// (path, device, inode), and it must still be that directory.
	rec, err := js.specs.Workdir(ctx, parentID)
	if err != nil {
		return "the calling job's working directory is not recorded; restart the job", http.StatusConflict
	}
	pdir, err := filepath.EvalSymlinks(rec.Path)
	if err != nil || !sameDir(pdir, rec) {
		return "the calling job's working directory changed since it started", http.StatusConflict
	}
	if req.Spec.Dir == "" || !filepath.IsAbs(req.Spec.Dir) {
		return "spec.dir must be an absolute path", http.StatusBadRequest
	}
	cdir, err := filepath.EvalSymlinks(req.Spec.Dir)
	if err != nil || !job.WithinDir(pdir, cdir) {
		return "spec.dir must be inside the calling job's working directory", http.StatusBadRequest
	}
	if fi, err := os.Stat(cdir); err != nil || !fi.IsDir() {
		return "spec.dir must be inside the calling job's working directory", http.StatusBadRequest
	}
	req.Spec.Dir = cdir
	return "", 0
}

// sameDir reports whether path is the directory recorded in w.
func sameDir(path string, w job.Workdir) bool {
	fi, err := os.Stat(path)
	if err != nil || !fi.IsDir() {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && uint64(st.Dev) == w.Dev && uint64(st.Ino) == w.Ino
}

var (
	envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// Variables a child never gets, even when its parent has them: they change
	// what code runs in the child's process before any hook does, or where it
	// sends its traffic (ADR-0014 §3, §4). Matched case-insensitively.
	deniedEnvPrefix = []string{"SWAPOS_", "LD_", "CLAUDE_", "ANTHROPIC_", "NODE_", "GIT_", "SSL_", "XDG_", "PYTHON", "MALLOC_"}
	deniedEnvSuffix = []string{"_PROXY"}
	deniedEnvExact  = []string{"BASH_ENV", "ENV", "GLIBC_TUNABLES", "GCONV_PATH", "LOCPATH", "TMPDIR", "HOME", "PATH",
		"RUBYOPT", "RUBYLIB", "PERL5OPT", "PERL5LIB", "PERLLIB", "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "JDK_JAVA_OPTIONS",
		"PROMPT_COMMAND", "SHELLOPTS", "BASHOPTS", "PS4", "NLSPATH", "HOSTALIASES", "RES_OPTIONS",
		"GOFLAGS", "GOENV", "GOROOT", "GOTOOLCHAIN"}
)

func deniedChildEnv(key string) bool {
	k := strings.ToUpper(key)
	for _, p := range deniedEnvPrefix {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	for _, p := range deniedEnvSuffix {
		if strings.HasSuffix(k, p) {
			return true
		}
	}
	return slices.Contains(deniedEnvExact, k)
}

// checkChildEnv vets a child's extra_env: every entry is KEY=VALUE with a plain
// key, the entry is one the parent's own spec sets with the same value (an
// allowlist: a child gets no variable, and no value, its parent was not given),
// and the key is not on the deny list. It returns an error text, or "".
func checkChildEnv(child, parent []string) string {
	have := map[string]string{}
	for _, kv := range parent {
		k, v, _ := strings.Cut(kv, "=")
		have[k] = v
	}
	for _, kv := range child {
		k, v, ok := strings.Cut(kv, "=")
		pv, has := have[k]
		switch {
		case !ok || !envKeyRe.MatchString(k):
			return "extra_env entries must be KEY=VALUE with a key of letters, digits and _"
		case deniedChildEnv(k):
			return "extra_env may not set " + k
		case !has:
			return "extra_env may only set variables the calling job's own extra_env sets, not " + k
		case v != pv:
			return "extra_env value of " + k + " must be the calling job's own"
		}
	}
	return ""
}

// Audit quota of one job (ADR-0014 §6): a token bucket for the rate and a byte
// total for the life of the daemon, so a job cannot fill the state disk.
const (
	auditRate      = 20      // records per second
	auditBurst     = 100     // records
	auditByteQuota = 8 << 20 // bytes of request bodies per job
	auditIdleKeep  = 24 * time.Hour
)

type auditBucket struct {
	tokens float64
	last   time.Time
	bytes  int64
}

type auditQuota struct {
	clk   clock.Clock
	mu    sync.Mutex
	jobs  map[string]*auditBucket
	swept time.Time
}

// auditKey is whose audit budget a request spends: the caller's job; a weak
// caller (whose job may be a reused pid's) gets a budget of its own, so it cannot
// burn the real job's. Without cgroups no caller can be told apart and the
// budget is per peer uid: all jobs share one uid, so one job can exhaust the
// audit of every job until the daemon restarts. That mode has no isolation
// between jobs anyway.
func auditKey(ctx context.Context, c Caller) string {
	switch {
	case c.Job != "" && c.Weak:
		return "weak:" + c.Job
	case c.Job != "":
		return c.Job
	}
	if p := PeerFrom(ctx); p.Known {
		return fmt.Sprintf("uid:%d", p.UID)
	}
	return "unknown"
}

// admit says whether job may send another record; when not it returns the reason
// and how long to wait.
func (q *auditQuota) admit(jobID string) (string, time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.clk.Now()
	if now.Sub(q.swept) >= time.Minute { // not on every request
		q.swept = now
		for k, b := range q.jobs {
			// A bucket that holds spent quota is never forgotten: the quota is for
			// the life of the daemon, and a day of quiet must not refill it.
			if b.bytes == 0 && now.Sub(b.last) > auditIdleKeep {
				delete(q.jobs, k)
			}
		}
	}
	b := q.jobs[jobID]
	if b == nil {
		b = &auditBucket{tokens: auditBurst, last: now}
		q.jobs[jobID] = b
	}
	if b.bytes >= auditByteQuota {
		b.last = now
		return "this job has used its audit quota", 0
	}
	b.tokens = min(auditBurst, b.tokens+now.Sub(b.last).Seconds()*auditRate)
	b.last = now
	if b.tokens < 1 {
		return "too many audit records from this job", time.Duration((1 - b.tokens) / auditRate * float64(time.Second))
	}
	b.tokens--
	return "", 0
}

func (q *auditQuota) add(jobID string, n int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if b := q.jobs[jobID]; b != nil {
		b.bytes += n
	}
}

// countingBody counts the bytes a handler read.
type countingBody struct {
	io.ReadCloser
	n int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n += int64(n)
	return n, err
}

// capLimits applies the parent's cgroup limits to the child spec: a parent limit
// is inherited when the child sets none and may not be exceeded. It returns an
// error text, or "".
func capLimits(c *job.RunSpec, p job.RunSpec) string {
	if p.CPU > 0 {
		if c.CPU == 0 {
			c.CPU = p.CPU
		}
		if c.CPU > p.CPU {
			return "cpu must not exceed the calling job's"
		}
	}
	for _, f := range []struct {
		name  string
		c     *uint64
		limit uint64
	}{{"memory_max", &c.MemoryMax, p.MemoryMax}, {"pids_max", &c.PidsMax, p.PidsMax}} {
		if f.limit > 0 {
			if *f.c == 0 {
				*f.c = f.limit
			}
			if *f.c > f.limit {
				return f.name + " must not exceed the calling job's"
			}
		}
	}
	// Swap: no_swap beats swap_max (cgroup.Limits), and a parent's no_swap sticks.
	switch {
	case p.NoSwap:
		c.NoSwap, c.SwapMax = true, 0
	case p.SwapMax > 0 && !c.NoSwap:
		if c.SwapMax == 0 {
			c.SwapMax = p.SwapMax
		}
		if c.SwapMax > p.SwapMax {
			return "swap_max must not exceed the calling job's"
		}
	}
	return ""
}

// treeSize counts the jobs below root (breadth first), stopping once it has
// counted more than stopAt.
func (h *handler) treeSize(ctx context.Context, root string, stopAt int) (int, error) {
	seen := map[string]bool{root: true}
	queue := []string{root}
	for len(queue) > 0 && len(seen)-1 <= stopAt {
		cur := queue[0]
		queue = queue[1:]
		kids, err := h.b.Children(ctx, cur)
		if err != nil {
			return 0, err
		}
		for _, k := range kids {
			if !seen[k.ID] {
				seen[k.ID] = true
				queue = append(queue, k.ID)
			}
		}
	}
	return len(seen) - 1, nil
}

// rateLimiter allows max events per window and key (a sliding window). Every
// call to allow counts, even one that is refused later in the request: the limit
// is on tries, not on successes.
type rateLimiter struct {
	clk  clock.Clock
	max  int
	win  time.Duration
	mu   sync.Mutex
	hits map[string][]time.Time
}

// allow records an attempt for key. When the limit is reached it returns false
// and how long until the oldest attempt leaves the window; that attempt is not
// recorded.
func (l *rateLimiter) allow(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clk.Now()
	for k, ts := range l.hits { // forget old attempts, and empty keys
		i := 0
		for i < len(ts) && !ts[i].After(now.Add(-l.win)) {
			i++
		}
		if i == len(ts) {
			delete(l.hits, k)
		} else if i > 0 {
			l.hits[k] = ts[i:]
		}
	}
	ts := l.hits[key]
	if len(ts) >= l.max {
		return false, ts[0].Add(l.win).Sub(now)
	}
	l.hits[key] = append(ts, now)
	return true, 0
}
