package claude

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/job"
)

// The fake here has the pid of a real process (this one) that runs in another
// directory, so the cwd check fails and the runtime kills the fake and waits for
// it. The fake must end then, or the test run hangs until its timeout.
func TestKilledFakeProcessExits(t *testing.T) {
	old := cwdCheckWait
	cwdCheckWait = 50 * time.Millisecond
	defer func() { cwdCheckWait = old }()

	f := newFixture(t)
	good := openDirHandle(t, t.TempDir())
	f.rt.cfg.OnWorkdir = func(string, string) (*VerifiedDir, error) {
		dup, err := os.Open(good.Path)
		return &VerifiedDir{File: dup, Path: good.Path}, err
	}
	p := &fakeProc{pid: os.Getpid(), done: make(chan struct{})}
	f.rt.cfg.Starter = &oneProcStarter{p: p}
	res := make(chan error, 1)
	go func() { res <- f.rt.Start(context.Background(), &job.Job{ID: "job1"}) }()
	select {
	case err := <-res:
		if !errors.Is(err, ErrWorkdirRefused) {
			t.Fatalf("Start = %v, want ErrWorkdirRefused", err)
		}
	case <-time.After(10 * time.Second):
		p.finish()
		t.Fatal("Start hangs on a killed fake process")
	}
}
