package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/swapos-dev/swapos/internal/agent/claude"
	"github.com/swapos-dev/swapos/internal/ctxguard"
)

// With job_user the hooks run with SWAPOS_STATE_DIR=<job_state_dir>/<id> and write
// the handoff at ctxguard.HandoffPath of that dir. The runtime reads it from
// there: both sides must agree on the layout.
func TestHandoffLayoutMatchesTheHook(t *testing.T) {
	base := t.TempDir()
	d := &claude.JobDirs{HomeRoot: filepath.Join(base, "home"), StateRoot: filepath.Join(base, "state"), UID: os.Getuid(), GID: os.Getgid()}
	for _, p := range []string{d.HomeRoot, d.StateRoot} {
		if err := os.Mkdir(p, 0o711); err != nil {
			t.Fatal(err)
		}
	}
	_, state, err := d.Ensure("job-1")
	if err != nil {
		t.Fatal(err)
	}
	const session = "11111111-2222-4333-8444-555555555555"
	hookPath, err := ctxguard.HandoffPath(state, session) // what the hook inside the job writes
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(hookPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookPath, []byte("handoff text"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The runtime reads <state root>/<job-id>/handoff/<session>.md (reading itself
	// is tested in the claude package).
	rel, err := filepath.Rel(d.StateRoot, hookPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("job-1", "handoff", session+".md"); rel != want {
		t.Fatalf("hook writes %s below the state root, runtime reads %s", rel, want)
	}
}
