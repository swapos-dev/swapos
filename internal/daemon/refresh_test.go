package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/account/creds"
	"github.com/swapos-dev/swapos/internal/audit"
)

// Safety net: no daemon test may reach the real token endpoint.
func init() {
	newTokenEndpoint = func() creds.TokenEndpoint { return &fakeTokenEP{err: errors.New("no network in tests")} }
}

type fakeTokenEP struct {
	mu    sync.Mutex
	err   error
	calls int
}

func (f *fakeTokenEP) Refresh(context.Context, string) (creds.TokenResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return creds.TokenResponse{}, f.err
	}
	return creds.TokenResponse{AccessToken: "at-new-fake", RefreshToken: "rt-new-fake", ExpiresIn: 8 * time.Hour}, nil
}

func (f *fakeTokenEP) callCount() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

// soonCreds rewrites the account's stored login so it expires in 5 minutes.
func soonCreds(t *testing.T, credDir, name string) {
	t.Helper()
	login := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"at-old-fake","refreshToken":"rt-old-fake","expiresAt":%d,"scopes":["user:inference"]}}`,
		time.Now().Add(5*time.Minute).UnixMilli())
	if err := os.WriteFile(filepath.Join(credDir, name, ".credentials.json"), []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitRow(t *testing.T, r *rig, name string, ok func(v accountRow) bool) accountRow {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		rows, err := r.client.Accounts(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range rows {
			row := accountRow{v.Name, v.RefreshEnabled, v.Relogin, v.TokenExpiresAt, v.Eligible}
			if v.Name == name && ok(row) {
				return row
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("account %s never reached the wanted state: %+v\n%s", name, rows, r.logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type accountRow struct {
	name     string
	refresh  bool
	relogin  bool
	tokenExp time.Time
	eligible bool
}

func TestTokenRefreshIsWiredAndAudited(t *testing.T) {
	ep := &fakeTokenEP{}
	old := newTokenEndpoint
	newTokenEndpoint = func() creds.TokenEndpoint { return ep }
	t.Cleanup(func() { newTokenEndpoint = old })

	var credDir string
	r := startWith(t, 0, func(cfg *Config, work string) {
		file, cd, runDir := poolFiles(t, work, "accounts:\n  - {name: main}\n  - {name: laptop, refresh: false}\n", "main", "laptop")
		credDir = cd
		soonCreds(t, cd, "main")
		soonCreds(t, cd, "laptop")
		poolMut(file, cd, runDir)(cfg, work)
	})
	row := waitRow(t, r, "main", func(v accountRow) bool { return v.tokenExp.After(time.Now().Add(7 * time.Hour)) })
	if !row.refresh || row.relogin {
		t.Errorf("row = %+v", row)
	}
	// refresh: false is shown, never refreshed
	lap := waitRow(t, r, "laptop", func(v accountRow) bool { return !v.tokenExp.IsZero() })
	if lap.refresh || lap.tokenExp.After(time.Now().Add(time.Hour)) {
		t.Errorf("laptop = %+v", lap)
	}
	if n := ep.callCount(); n != 1 {
		t.Errorf("endpoint calls = %d, want 1 (main only)", n)
	}
	stored, err := os.ReadFile(filepath.Join(credDir, "main", ".credentials.json"))
	if err != nil || !strings.Contains(string(stored), "at-new-fake") || !strings.Contains(string(stored), "rt-new-fake") {
		t.Errorf("source not updated: %v", err)
	}

	raw, _ := os.ReadFile(filepath.Join(r.cfg.StateDir, "audit", audit.AccountsFile))
	var found bool
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec audit.AccountRecord
		if json.Unmarshal([]byte(l), &rec) == nil && rec.Route == "token-refresh" && rec.Account == "main" && strings.HasPrefix(rec.Detail, "refreshed") && rec.Result == "ok" {
			found = true
		}
	}
	if !found {
		t.Errorf("no refreshed audit record:\n%s", raw)
	}
	for _, secret := range []string{"at-new-fake", "rt-new-fake", "at-old-fake", "rt-old-fake"} {
		if strings.Contains(string(raw), secret) || strings.Contains(r.logs.String(), secret) {
			t.Errorf("%s leaked into the audit log or the daemon log", secret)
		}
	}
}

func TestDeadGrantMarksReloginAndReloginDoneClears(t *testing.T) {
	old := newTokenEndpoint
	newTokenEndpoint = func() creds.TokenEndpoint { return &fakeTokenEP{err: creds.ErrDeadGrant} }
	t.Cleanup(func() { newTokenEndpoint = old })

	r := startWith(t, 0, func(cfg *Config, work string) {
		file, cd, runDir := poolFiles(t, work, "accounts:\n  - {name: main}\n", "main")
		soonCreds(t, cd, "main")
		poolMut(file, cd, runDir)(cfg, work)
	})
	row := waitRow(t, r, "main", func(v accountRow) bool { return v.relogin })
	if row.eligible {
		t.Errorf("relogin account is eligible: %+v", row)
	}
	v, err := r.client.ReloginDone(context.Background(), "main")
	if err != nil || v.Relogin {
		t.Fatalf("relogin-done: %+v %v", v, err)
	}
	if _, err := r.client.ReloginDone(context.Background(), "nope"); err == nil {
		t.Error("unknown account accepted")
	}
	raw, _ := os.ReadFile(filepath.Join(r.cfg.StateDir, "audit", audit.AccountsFile))
	if !strings.Contains(string(raw), "relogin_required") || !strings.Contains(string(raw), "relogin-done") {
		t.Errorf("audit log:\n%s", raw)
	}
}
