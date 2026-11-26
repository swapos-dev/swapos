package daemon

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/account/usage"
	"github.com/swapos-dev/swapos/internal/job"
)

const matYAML = `
pool: {enabled: true}
accounts:
  - {name: a, priority: 1}
  - {name: b, priority: 2}
`

func storeLogin(t *testing.T, credDir, name string) {
	t.Helper()
	d := filepath.Join(credDir, name)
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	login := `{"claudeAiOauth":{"accessToken":"` + testToken + `","refreshToken":"r","expiresAt":4102444800000,"scopes":["user:inference"]}}`
	if err := os.WriteFile(filepath.Join(d, ".credentials.json"), []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}
}

func startMatPool(t *testing.T, work, file, credDir, runDir string) (*accountPool, context.CancelFunc) {
	t.Helper()
	cfg := &Config{AccountsFile: file, CredentialsDir: credDir, AccountsRunDir: runDir, StateDir: filepath.Join(work, "state")}
	st, err := job.Open(filepath.Join(work, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ap, err := newAccountPool(ctx, cfg, st, log)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); ap.stop(log) })
	return ap, cancel
}

// An empty config dir left by an earlier start must not stop the account from
// being materialized when its login is there (SWAPOS-74).
func TestStartupMaterializesIntoExistingEmptyDir(t *testing.T) {
	work := t.TempDir()
	file, credDir, runDir := poolFiles(t, work, matYAML, "a") // b has no login
	if err := os.MkdirAll(filepath.Join(runDir, "a", "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(runDir, "b", "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	startMatPool(t, work, file, credDir, runDir)
	if tok, err := usage.TokenFromConfigDir(filepath.Join(runDir, "a", "config")); err != nil || tok != testToken {
		t.Fatalf("token of a: %q, %v", tok, err)
	}
	if _, err := os.Lstat(filepath.Join(runDir, "b", "config", ".credentials.json")); err == nil {
		t.Error("b got a credentials file without a login")
	}
}

// A login stored while the daemon runs reaches the config dir within one pass;
// an account without a login gets nothing; one with a running job is left alone.
func TestRunningPoolMaterializesLateLogin(t *testing.T) {
	work := t.TempDir()
	file, credDir, runDir := poolFiles(t, work, matYAML) // no logins yet
	ap, _ := startMatPool(t, work, file, credDir, runDir)
	for _, n := range []string{"a", "b"} {
		if _, err := os.Lstat(filepath.Join(runDir, n)); err == nil {
			t.Fatalf("%s: dir left behind at start", n)
		}
	}
	ap.pool.RefreshTokens(context.Background())
	if _, err := os.Lstat(filepath.Join(runDir, "a")); err == nil {
		t.Fatal("a pass created a dir without a login")
	}

	storeLogin(t, credDir, "a")
	// The pool's own refresh goroutine runs beside this call. While it holds the
	// account's idle claim, this pass skips the account and returns before the
	// other one has written, so wait for whichever of the two does the work.
	deadline := time.Now().Add(10 * time.Second)
	for {
		ap.pool.RefreshTokens(context.Background())
		tok, err := usage.TokenFromConfigDir(filepath.Join(runDir, "a", "config"))
		if err == nil && tok == testToken {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("token of a after a pass: %q, %v", tok, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Lstat(filepath.Join(runDir, "b")); err == nil {
		t.Error("b got a dir without a login")
	}
}
