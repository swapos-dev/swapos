package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/audit"
	"github.com/swapos-dev/swapos/internal/job"
)

// Limits of the tools.
const (
	DefaultWaitSeconds = 300
	MaxWaitSeconds     = 1800

	maxDaemonMessage = 512  // bytes of a daemon error passed on
	maxEventDetail   = 1024 // bytes of one event's detail
	maxDurationLen   = 64
)

const (
	idPattern   = `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`
	kindPattern = `^[a-z][a-z0-9._]{0,63}$`
)

var (
	// idRe is the daemon's job id rule. It is checked here too: "." and ".." in
	// a request path would be redirected to another route.
	idRe   = regexp.MustCompile(idPattern)
	kindRe = regexp.MustCompile(kindPattern)
)

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func object(required []string, props map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

func prop(typ, desc string, more ...any) map[string]any {
	m := map[string]any{"type": typ, "description": desc}
	for i := 0; i+1 < len(more); i += 2 {
		m[more[i].(string)] = more[i+1]
	}
	return m
}

var idProp = prop("string", "job id", "pattern", idPattern)

var toolList = []tool{
	{"job_submit", "Submit a supervised SwapOS job and return it. Inside a job the new job is a child of the " +
		"calling job and is limited by it. Each call creates a new job; if a call is cancelled or times out, " +
		"the job may still have been created.",
		object([]string{"prompt", "workdir"}, map[string]any{
			"prompt":            prop("string", "the task: the first prompt of the new job", "minLength", 1),
			"workdir":           prop("string", "absolute path of the job's working directory; for a child job, inside the caller's", "minLength", 1),
			"expected_duration": prop("string", "expected duration, e.g. 30m"),
			"max_runtime":       prop("string", "runtime limit, e.g. 4h"),
			"extra_env": prop("array", "KEY=VALUE entries; a child job may only repeat entries of the calling job's own extra_env",
				"items", map[string]any{"type": "string"}),
		})},
	{"job_status", "Return one job: state, reason, times and, when kept, its task ledger.",
		object([]string{"id"}, map[string]any{"id": idProp})},
	{"job_wait", "Wait until a job is done, failed, cancelled, overrun or waiting_reset, or until the timeout. " +
		"Returns {timed_out, job}; call again if it timed out. While a job has an unfinished child it is " +
		"not taken for stalled; to wait longer than 10 minutes for any other job, use several shorter calls.",
		object([]string{"id"}, map[string]any{
			"id": idProp,
			"timeout_seconds": prop("integer", "longest wait in seconds", "minimum", 1,
				"maximum", MaxWaitSeconds, "default", DefaultWaitSeconds),
		})},
	{"job_events", fmt.Sprintf("Return a job's events, oldest first, at most %d. `more` counts the ones left out: "+
		"call again with `after` set to the last id.", api.MaxEventsFiltered),
		object([]string{"id"}, map[string]any{
			"id":    idProp,
			"after": prop("integer", "only events with a larger id", "minimum", 0),
			"kind":  prop("string", "only events of this kind, e.g. state", "pattern", kindPattern),
		})},
}

var toolFuncs = map[string]func(*Server, context.Context, args) map[string]any{
	"job_submit": (*Server).jobSubmit,
	"job_status": (*Server).jobStatus,
	"job_wait":   (*Server).jobWait,
	"job_events": (*Server).jobEvents,
}

// args are the arguments of one tool call. Names are matched exactly.
type args map[string]json.RawMessage

func (a args) only(names ...string) error {
	for k := range a {
		if !slices.Contains(names, k) {
			return fmt.Errorf("unknown argument %q", audit.Truncate(k, maxEchoed))
		}
	}
	return nil
}

// str returns a string argument; "" when an optional one is absent.
func (a args) str(name string, required bool) (string, error) {
	raw, ok := a[name]
	if !ok {
		if required {
			return "", fmt.Errorf("%s is required", name)
		}
		return "", nil
	}
	s, ok := jsonString(raw)
	if !ok {
		return "", fmt.Errorf("%s must be a string", name)
	}
	if required && s == "" {
		return "", fmt.Errorf("%s must not be empty", name)
	}
	return s, nil
}

func (a args) integer(name string, def, lo, hi int64) (int64, error) {
	raw, ok := a[name]
	if !ok {
		return def, nil
	}
	n, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("%s must be an integer from %d to %d", name, lo, hi)
	}
	return n, nil
}

func (a args) strings(name string) ([]string, error) {
	raw, ok := a[name]
	if !ok {
		return nil, nil
	}
	bad := fmt.Errorf("%s must be an array of strings", name)
	var items []json.RawMessage
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &items) != nil {
		return nil, bad
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		s, ok := jsonString(it)
		if !ok {
			return nil, bad
		}
		out = append(out, s)
	}
	return out, nil
}

func (a args) jobID() (string, error) {
	id, err := a.str("id", true)
	if err == nil && !idRe.MatchString(id) {
		err = errors.New("id must match " + idPattern)
	}
	return id, err
}

// toolError is the text of a failed tool call.
type toolError struct {
	Error      string `json:"error"`
	Status     int    `json:"status,omitempty"`
	RetryAfter int64  `json:"retry_after_seconds,omitempty"`
}

func textResult(v any, isError bool) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		b, isError = []byte(`{"error":"internal error"}`), true
	}
	return map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}, "isError": isError}
}

func okResult(v any) map[string]any          { return textResult(v, false) }
func errorResult(e toolError) map[string]any { return textResult(e, true) }
func badArgs(err error) map[string]any       { return errorResult(toolError{Error: err.Error()}) }

// apiError turns a client error into a short tool error.
func apiError(err error) map[string]any {
	var se *api.StatusError
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &se):
		if se.Status == http.StatusNotFound {
			return errorResult(toolError{Error: "not found", Status: se.Status})
		}
		return errorResult(toolError{Error: clip(se.Message, maxDaemonMessage), Status: se.Status,
			RetryAfter: int64(se.RetryAfter / time.Second)})
	case errors.Is(err, context.DeadlineExceeded):
		return errorResult(toolError{Error: "the daemon did not answer in time"})
	case errors.As(err, &syn), errors.As(err, &typ):
		return errorResult(toolError{Error: "invalid answer from the daemon"})
	}
	return errorResult(toolError{Error: "cannot reach the daemon"})
}

// clip cuts s to at most n bytes, the "…" that marks the cut included.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return audit.Truncate(s, n-len("…"))
}

func (s *Server) jobSubmit(ctx context.Context, a args) map[string]any {
	if err := a.only("prompt", "workdir", "expected_duration", "max_runtime", "extra_env"); err != nil {
		return badArgs(err)
	}
	prompt, err1 := a.str("prompt", true)
	dir, err2 := a.str("workdir", true)
	expected, err3 := a.str("expected_duration", false)
	maxRun, err4 := a.str("max_runtime", false)
	env, err5 := a.strings("extra_env")
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		return badArgs(err)
	}
	if len(expected) > maxDurationLen || len(maxRun) > maxDurationLen {
		return badArgs(errors.New("a duration is too long"))
	}
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()
	// No parent id: on the job socket the daemon sets the calling job.
	v, err := s.api.Submit(ctx, api.SubmitRequest{
		ExpectedDuration: expected, MaxRuntime: maxRun,
		Spec: job.RunSpec{Dir: dir, Prompt: prompt, ExtraEnv: env},
	})
	if err != nil {
		return apiError(err)
	}
	return okResult(v)
}

func (s *Server) jobStatus(ctx context.Context, a args) map[string]any {
	if err := a.only("id"); err != nil {
		return badArgs(err)
	}
	id, err := a.jobID()
	if err != nil {
		return badArgs(err)
	}
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()
	v, err := s.api.Get(ctx, id)
	if err != nil {
		return apiError(err)
	}
	return okResult(v)
}

// waitResult is the answer of job_wait. Job is the last view read; it is absent
// only when the daemon did not answer once before the timeout.
type waitResult struct {
	TimedOut bool         `json:"timed_out"`
	Job      *api.JobView `json:"job,omitempty"`
}

// waitOver reports whether job_wait returns for a job in this state.
func waitOver(state string) bool {
	st := job.State(state)
	return st.Terminal() || st == job.Overrun || st == job.WaitingReset
}

func (s *Server) jobWait(ctx context.Context, a args) map[string]any {
	if err := a.only("id", "timeout_seconds"); err != nil {
		return badArgs(err)
	}
	id, err1 := a.jobID()
	secs, err2 := a.integer("timeout_seconds", DefaultWaitSeconds, 1, MaxWaitSeconds)
	if err := errors.Join(err1, err2); err != nil {
		return badArgs(err)
	}
	wctx, cancel := context.WithTimeout(ctx, time.Duration(secs)*time.Second)
	defer cancel()
	var last *api.JobView
	for delay := s.pollMin; ; delay = min(2*delay, s.pollMax) {
		v, err := s.api.Get(wctx, id)
		switch {
		case err == nil:
			last = &v
			if waitOver(v.State) {
				return okResult(waitResult{Job: last})
			}
		case wctx.Err() == nil:
			return apiError(err)
		}
		t := time.NewTimer(delay)
		select {
		case <-wctx.Done():
			t.Stop()
			if ctx.Err() != nil { // cancelled: the answer is dropped
				return errorResult(toolError{Error: "cancelled"})
			}
			return okResult(waitResult{TimedOut: true, Job: last})
		case <-t.C:
		}
	}
}

type eventsResult struct {
	Events []api.EventView `json:"events"`
	More   int             `json:"more"`
}

func (s *Server) jobEvents(ctx context.Context, a args) map[string]any {
	if err := a.only("id", "after", "kind"); err != nil {
		return badArgs(err)
	}
	id, err1 := a.jobID()
	after, err2 := a.integer("after", 0, 0, 1<<63-1)
	kind, err3 := a.str("kind", false)
	if err := errors.Join(err1, err2, err3); err != nil {
		return badArgs(err)
	}
	if _, set := a["kind"]; set && !kindRe.MatchString(kind) {
		return badArgs(errors.New("kind must match " + kindPattern))
	}
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()
	// Always the filtered form of the route: the daemon caps that one.
	evs, more, err := s.api.EventsAfter(ctx, id, after, kind)
	if err != nil {
		return apiError(err)
	}
	if n := len(evs) - api.MaxEventsFiltered; n > 0 {
		evs, more = evs[:api.MaxEventsFiltered], more+n
	}
	for i := range evs {
		evs[i].Detail = clip(evs[i].Detail, maxEventDetail)
	}
	if evs == nil {
		evs = []api.EventView{}
	}
	return okResult(eventsResult{Events: evs, More: more})
}
