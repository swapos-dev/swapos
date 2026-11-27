package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/audit"
)

func TestPoolAPIUnlimitCapAndErrors(t *testing.T) {
	ctx := context.Background()
	a := newTestPoolAPI(t, &scriptedSource{})
	if err := a.Unlimit(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := a.Unlimit(ctx, "zzz"); !errors.Is(err, api.ErrUnknownAccount) {
		t.Fatalf("Unlimit unknown = %v", err)
	}
	// the hourly cap on manual refreshes: the 5th is a RetryError, however the
	// poller would have answered
	var re *api.RetryError
	var last error
	for i := 0; i < 5; i++ {
		last = a.Refresh(ctx, "b")
	}
	if !errors.As(last, &re) || re.After <= 0 || !strings.Contains(re.Msg, "per hour") {
		t.Fatalf("5th refresh = %v", last)
	}
	// an error the adapter does not classify is passed on as it is: the API
	// turns it into "internal error" and logs it
	if err := mapErr(errors.New("open /secret/path: denied")); err == nil || errors.Is(err, api.ErrInvalid) || errors.Is(err, api.ErrUnknownAccount) {
		t.Fatalf("mapErr = %v", err)
	}
}

func TestAccountRoutesAreAuditedInTheStateDir(t *testing.T) {
	r := startWith(t, 0, func(cfg *Config, work string) {
		poolMut(poolFiles(t, work, "accounts:\n  - {name: main}\n", "main"))(cfg, work)
	})
	ctx := context.Background()
	if _, err := r.client.Drain(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.client.Unlimit(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.client.Drain(ctx, "nope"); err == nil {
		t.Fatal("drain of an unknown account worked")
	}
	path := filepath.Join(r.cfg.StateDir, "audit", audit.AccountsFile)
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("audit file: %v %v", fi, err)
	}
	if di, err := os.Stat(filepath.Dir(path)); err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("audit dir: %v %v", di, err)
	}
	raw, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatalf("%d audit lines, want 3:\n%s", len(lines), raw)
	}
	var recs [3]audit.AccountRecord
	for i, l := range lines {
		if err := json.Unmarshal([]byte(l), &recs[i]); err != nil {
			t.Fatal(err)
		}
	}
	if recs[0].Route != "POST /v1/accounts/{name}/drain" || recs[0].Result != "ok" || recs[0].PeerUID != int64(os.Getuid()) ||
		recs[0].PeerPID != int64(os.Getpid()) || recs[1].Route != "POST /v1/accounts/{name}/unlimit" || recs[2].Status != 404 {
		t.Fatalf("records = %+v", recs)
	}
}
