package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/swapos-dev/swapos/internal/account/pool"
	"github.com/swapos-dev/swapos/internal/account/usage"
	"github.com/swapos-dev/swapos/internal/api"
)

// poolAPI serves the account routes from the pool.
type poolAPI struct {
	p *pool.Pool
	// usageSources is false when no usage source is enabled (refresh has
	// nothing to poll).
	usageSources bool
}

var _ api.Accounts = poolAPI{}

// apiErr carries a pool error's text under an API error kind.
type apiErr struct {
	kind error
	msg  string
}

func (e apiErr) Error() string { return e.msg }
func (e apiErr) Unwrap() error { return e.kind }

// mapErr turns pool errors into the API's error kinds.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.TrimPrefix(err.Error(), "pool: ")
	switch {
	case errors.Is(err, pool.ErrUnknownAccount):
		return apiErr{api.ErrUnknownAccount, msg}
	case errors.Is(err, pool.ErrInvalid):
		return apiErr{api.ErrInvalid, msg}
	case errors.Is(err, pool.ErrNoUsage):
		return apiErr{api.ErrUnavailable, "no usage poller"}
	}
	return err
}

func (a poolAPI) Accounts(ctx context.Context) ([]api.AccountView, error) {
	rows, err := a.p.Table(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]api.AccountView, 0, len(rows))
	for _, r := range rows {
		v := api.AccountView{
			Name: r.Name, Kind: r.Kind, Tags: r.Tags,
			UsageSource: r.UsageSource, FetchedAt: r.FetchedAt, Stale: r.Stale,
			Poll: api.PollView{LastError: r.Poll.LastError, LastSuccess: r.Poll.LastSuccess,
				NextPoll: r.Poll.NextPoll, BlockedUntil: r.Poll.BlockedUntil},
			ExpiresAt: r.ExpiresAt, Running: r.Running, Drained: r.Drained,
			LimitedUntil: r.LimitedUntil, Unavailable: r.Unavailable,
			Eligible: r.Eligible, Reason: r.Reason,
			RefreshEnabled: r.RefreshEnabled, Relogin: r.Relogin, ReloginAt: r.ReloginAt,
			TokenExpiresAt: r.TokenExpiresAt, Refreshing: r.Refreshing,
		}
		if r.HasPriority {
			p := r.Priority
			v.Priority = &p
		}
		if len(r.Windows) > 0 {
			v.Usage = make(map[string]api.WindowView, len(r.Windows))
			for w, wu := range r.Windows {
				v.Usage[w] = api.WindowView{UsedPct: wu.UsedPct, ResetsAt: wu.ResetsAt}
			}
		}
		out = append(out, v)
	}
	return out, nil
}

func (a poolAPI) Drain(_ context.Context, name string) error   { return mapErr(a.p.Drain(name)) }
func (a poolAPI) Undrain(_ context.Context, name string) error { return mapErr(a.p.Undrain(name)) }
func (a poolAPI) ReloginDone(_ context.Context, name string) error {
	return mapErr(a.p.ReloginDone(name))
}
func (a poolAPI) Unlimit(_ context.Context, name string) error { return mapErr(a.p.Unlimit(name)) }

// Refresh polls now. A poller that is blocked (a 429, backoff) or was asked
// within its minimum spacing answers with how long to wait.
func (a poolAPI) Refresh(ctx context.Context, name string) error {
	if !a.usageSources {
		return apiErr{api.ErrUnavailable, "no usage source is enabled (usage.endpoint and usage.header_probe are both off)"}
	}
	err := a.p.Refresh(ctx, name)
	if err == nil {
		return nil
	}
	var blocked *usage.BlockedError
	var soon *usage.TooSoonError
	var capped *pool.RefreshLimitError
	switch {
	case errors.As(err, &capped):
		return &api.RetryError{After: capped.After, Msg: capped.Error()}
	case errors.As(err, &blocked):
		return &api.RetryError{After: time.Until(blocked.Until), Msg: blocked.Error()}
	case errors.As(err, &soon):
		return &api.RetryError{After: time.Until(soon.Until), Msg: soon.Error()}
	case errors.Is(err, usage.ErrBusy):
		return apiErr{api.ErrConflict, "a usage poll for this account is already running"}
	case errors.Is(err, pool.ErrUnknownAccount), errors.Is(err, pool.ErrNoUsage):
		return mapErr(err)
	}
	// The source's own error text may carry server detail: report the class only.
	return apiErr{api.ErrUpstream, fmt.Sprintf("usage refresh failed: %s", usage.ErrorClass(err))}
}

func (a poolAPI) SetExpires(_ context.Context, name, expiresAt string) error {
	t, err := a.p.ParseExpires(expiresAt)
	if err != nil {
		return mapErr(err)
	}
	return mapErr(a.p.SetExpires(name, t))
}

func (a poolAPI) Prefer(_ context.Context, jobID, account, strategy string) error {
	return mapErr(a.p.Prefer(jobID, account, strategy))
}

func (a poolAPI) PolicyTest(ctx context.Context, q api.PolicyQuery) (api.PolicyTestResponse, error) {
	d, lines, err := a.p.Dry(ctx, q.Project, q.Model, q.Long)
	if err != nil {
		return api.PolicyTestResponse{}, err
	}
	return api.NewPolicyTest(q, d, lines), nil
}
