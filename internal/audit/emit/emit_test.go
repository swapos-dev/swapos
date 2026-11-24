package emit

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/audit"
)

func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "swemit")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func record() audit.Record {
	return audit.Record{Time: time.Now(), SessionID: "s", ToolUseID: "t", Tool: "Bash", Cwd: "/w",
		Decision: audit.Deny, Summary: "git push -f"}
}

// serve runs h on a unix socket in dir and returns its path.
func serve(t *testing.T, dir string, h http.HandlerFunc) string {
	t.Helper()
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return sock
}

func fallbackFile(state string) string {
	return filepath.Join(state, "audit", audit.FallbackFile)
}

func TestEmitDaemonOKNoFallback(t *testing.T) {
	dir, state := shortDir(t), t.TempDir()
	var mu sync.Mutex
	var body []byte
	sock := serve(t, dir, func(w http.ResponseWriter, r *http.Request) {
		var b bytes.Buffer
		b.ReadFrom(r.Body)
		mu.Lock()
		body = b.Bytes()
		mu.Unlock()
		if r.Method != "POST" || r.URL.Path != "/v1/audit" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	t.Setenv("SWAPOS_SOCKET", sock)
	t.Setenv("SWAPOS_STATE_DIR", state)
	Emit(context.Background(), record())
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(string(body), `"decision":"deny"`) {
		t.Errorf("daemon got %q", body)
	}
	if _, err := os.Stat(fallbackFile(state)); err == nil {
		t.Error("fallback file written although the daemon answered")
	}
}

func TestEmitFallbacks(t *testing.T) {
	cases := map[string]func(t *testing.T) string{
		"no socket variable": func(*testing.T) string { return "" },
		"dead socket":        func(t *testing.T) string { return filepath.Join(shortDir(t), "none.sock") },
		"non-2xx": func(t *testing.T) string {
			return serve(t, shortDir(t), func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, `{"error":"no"}`, http.StatusBadRequest)
			})
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("SWAPOS_SOCKET", mk(t))
			t.Setenv("SWAPOS_STATE_DIR", state)
			Emit(context.Background(), record())
			res, err := audit.Read(filepath.Join(state, "audit"), audit.Filter{})
			if err != nil || len(res.Records) != 1 || res.Records[0].Summary != "git push -f" {
				t.Fatalf("%+v, %v", res, err)
			}
			if fi, _ := os.Stat(fallbackFile(state)); fi.Mode().Perm() != 0o600 {
				t.Errorf("mode %v", fi.Mode().Perm())
			}
		})
	}
}

func TestEmitSlowServerIsBounded(t *testing.T) {
	state := t.TempDir()
	release := make(chan struct{})
	sock := serve(t, shortDir(t), func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	t.Setenv("SWAPOS_SOCKET", sock)
	t.Setenv("SWAPOS_STATE_DIR", state)
	start := time.Now()
	Emit(context.Background(), record())
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Emit took %v", d)
	}
	if res, _ := audit.Read(filepath.Join(state, "audit"), audit.Filter{}); len(res.Records) != 1 {
		t.Fatalf("no fallback record: %+v", res)
	}
}

func TestEmitTotalFailureIsQuiet(t *testing.T) {
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "audit"), nil, 0o600); err != nil { // a file where the dir belongs
		t.Fatal(err)
	}
	t.Setenv("SWAPOS_SOCKET", "")
	t.Setenv("SWAPOS_STATE_DIR", state)
	var buf bytes.Buffer
	stderr = &buf
	defer func() { stderr = os.Stderr }()
	Emit(context.Background(), record())
	if got := buf.String(); strings.Count(got, "\n") != 1 || !strings.HasPrefix(got, "swapos audit:") {
		t.Errorf("stderr = %q", got)
	}
}

func TestEmitClampsLongFields(t *testing.T) {
	state := t.TempDir()
	t.Setenv("SWAPOS_SOCKET", "")
	t.Setenv("SWAPOS_STATE_DIR", state)
	r := record()
	r.Time = time.Time{}
	r.Reason = strings.Repeat("r", 10000)
	Emit(context.Background(), r)
	res, _ := audit.Read(filepath.Join(state, "audit"), audit.Filter{})
	if len(res.Records) != 1 || res.Skipped != 0 || res.Records[0].Time.IsZero() {
		t.Fatalf("%+v", res)
	}
}
