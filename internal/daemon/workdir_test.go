package daemon

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/job"
)

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWorkdirOwnerCheck(t *testing.T) {
	me := uint32(os.Getuid())
	dir := t.TempDir()
	if err := checkJobWorkdir(dir, me); err != nil {
		t.Fatalf("owned by the job uid: %v", err)
	}
	err := checkJobWorkdir(dir, me+1)
	if err == nil || !strings.Contains(err.Error(), "is owned by uid") || !strings.Contains(err.Error(), "chown") {
		t.Fatalf("a directory of another owner must be refused with a hint: %v", err)
	}
	if err := checkJobWorkdir(filepath.Join(dir, "missing"), me); err == nil {
		t.Error("missing directory must be refused")
	}
	f := filepath.Join(dir, "file")
	mustWrite(t, f, "x")
	if err := checkJobWorkdir(f, me); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("a file is not a working directory: %v", err)
	}
}

func TestWorkdirChecksTheSymlinkTarget(t *testing.T) {
	me := uint32(os.Getuid())
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "proj")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := checkJobWorkdir(link, me); err != nil {
		t.Fatal(err)
	}
	err := checkJobWorkdir(link, me+1)
	if err == nil || !strings.Contains(err.Error(), target) {
		t.Fatalf("the error must name the resolved path %s: %v", target, err)
	}
}

func TestWorkdirGitLayouts(t *testing.T) {
	me := uint32(os.Getuid())
	base := t.TempDir()

	// Plain checkout, working directory in a subdirectory.
	plain := filepath.Join(base, "plain")
	mustWrite(t, filepath.Join(plain, ".git", "HEAD"), "ref: refs/heads/main\n")
	mustWrite(t, filepath.Join(plain, "sub", "x"), "")
	if err := checkJobWorkdir(filepath.Join(plain, "sub"), me); err != nil {
		t.Fatalf("plain repo: %v", err)
	}

	// Linked worktree: .git file -> <repo>/.git/worktrees/wt, commondir -> ../..
	repo := filepath.Join(base, "repo")
	mustWrite(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	gitdir := filepath.Join(repo, ".git", "worktrees", "wt")
	mustWrite(t, filepath.Join(gitdir, "commondir"), "../..\n")
	wt := filepath.Join(base, "wt")
	mustWrite(t, filepath.Join(wt, ".git"), "gitdir: "+gitdir+"\n")
	if err := checkJobWorkdir(wt, me); err != nil {
		t.Fatalf("linked worktree: %v", err)
	}
	// With a relative gitdir (git >= 2.48 with relative worktrees).
	wt2 := filepath.Join(base, "wt2")
	mustWrite(t, filepath.Join(wt2, ".git"), "gitdir: ../repo/.git/worktrees/wt\n")
	if err := checkJobWorkdir(wt2, me); err != nil {
		t.Fatalf("relative gitdir: %v", err)
	}
	// Every path of the layout is checked: with a fake job uid the first owned-by-me
	// entry (the working dir) already fails, so also assert the resolved set.
	got, err := gitDirsOf(wt)
	if err != nil {
		t.Fatal(err)
	}
	wantSuffix := []string{"/wt/.git", "/repo/.git/worktrees/wt", "/repo/.git"}
	if len(got) != 3 {
		t.Fatalf("git paths = %v", got)
	}
	for i, s := range wantSuffix {
		if !strings.HasSuffix(got[i], s) {
			t.Errorf("git path %d = %s, want suffix %s", i, got[i], s)
		}
	}

	// Garbage .git file, no repository at all.
	bad := filepath.Join(base, "bad")
	mustWrite(t, filepath.Join(bad, ".git"), "not a gitdir file")
	if err := checkJobWorkdir(bad, me); err == nil {
		t.Error("a malformed .git file must be refused")
	}
	dangling := filepath.Join(base, "dangling")
	mustWrite(t, filepath.Join(dangling, ".git"), "gitdir: /nonexistent/x\n")
	if err := checkJobWorkdir(dangling, me); err == nil {
		t.Error("a .git file pointing nowhere must be refused")
	}
}

// Root-only: the working directory is the job's but the repository's common
// dir is root-owned (an existing root-owned clone with a job-owned worktree).
func TestWorkdirCommonDirOwnerRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to chown")
	}
	const job = 4242431
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	gitdir := filepath.Join(repo, ".git", "worktrees", "wt")
	mustWrite(t, filepath.Join(gitdir, "commondir"), "../..\n")
	wt := filepath.Join(base, "wt")
	mustWrite(t, filepath.Join(wt, ".git"), "gitdir: "+gitdir+"\n")
	for _, p := range []string{wt, filepath.Join(wt, ".git"), gitdir} {
		if err := os.Lchown(p, job, job); err != nil {
			t.Fatal(err)
		}
	}
	// base must be searchable by the job in real life; the check itself only stats.
	err := checkJobWorkdir(wt, job)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(repo, ".git")) {
		t.Fatalf("a root-owned common dir must be refused, naming it: %v", err)
	}
	if err := os.Lchown(filepath.Join(repo, ".git"), job, job); err != nil {
		t.Fatal(err)
	}
	if err := checkJobWorkdir(wt, job); err != nil {
		t.Fatalf("all job-owned: %v", err)
	}
}

// The refusal shown to the submitter is generic; the detail (paths, uids) is logged.
func TestWorkdirCheckerIsGenericAndLogsDetail(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	dir := t.TempDir()
	check := workdirChecker(uint32(os.Getuid())+1, log)
	err := check(dir)
	if !errors.Is(err, ErrWorkdirNotJobOwned) || err.Error() != "workdir must be owned by the job user" {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), dir) || !strings.Contains(buf.String(), dir) || !strings.Contains(buf.String(), "is owned by uid") {
		t.Fatalf("detail must be logged, not returned:\nerr=%v\nlog=%s", err, buf.String())
	}
	if err := workdirChecker(uint32(os.Getuid()), log)(dir); err != nil {
		t.Fatalf("owned dir: %v", err)
	}
}

// The validator is wired into the real handler: the check sees the decoded spec
// and the trailing-brace body that once slipped past a body sniffer is a 400.
func TestWorkdirValidatorThroughAPIHandler(t *testing.T) {
	var checked []string
	h := api.NewHandler(nil, nil, "v", api.WithSubmitValidator(func(_ context.Context, sp job.RunSpec) error {
		checked = append(checked, sp.Dir)
		return ErrWorkdirNotJobOwned
	}))
	for _, body := range []string{
		`{"spec":{"dir":"/w","prompt":"p"}}`,
		`{"spec":{"dir":"/w","prompt":"p"}}}`,
	} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest("POST", "/v1/jobs", strings.NewReader(body)))
		if rr.Code != 400 {
			t.Errorf("%q: %d %s, want 400", body, rr.Code, rr.Body)
		}
	}
	if len(checked) != 1 {
		t.Errorf("the validator should see exactly the one well-formed request, saw %v", checked)
	}
}
