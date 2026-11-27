//go:build unix

package claude

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// within runs fn and fails the test if it does not return in time.
func within(t *testing.T, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatal("call blocked (a FIFO transcript must never block the probe)")
	}
}

func TestProbeFIFOTranscriptDoesNotBlock(t *testing.T) {
	e := newEnv(t)
	if err := syscall.Mkfifo(e.main, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	within(t, 5*time.Second, func() {
		_, err := e.p.Observe(context.Background(), e.job)
		if !errors.Is(err, ErrNotRegular) {
			t.Errorf("err = %v, want ErrNotRegular", err)
		}
	})
}

func TestProbeFIFOSubagentAndMetaDoNotBlock(t *testing.T) {
	e := newEnv(t)
	e.add("assistant1.jsonl")
	sub := e.subPath("fifo")
	if err := os.MkdirAll(filepath.Dir(sub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(sub, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	meta := filepath.Join(filepath.Dir(sub), "agent-fifo.meta.json")
	if err := syscall.Mkfifo(meta, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	within(t, 5*time.Second, func() {
		if o := e.observe(); !o.LastProgress.Equal(ts(10, 1, 0)) {
			t.Errorf("main transcript still read: %+v", o)
		}
		if got := e.p.readToolUseID(meta); got != "" {
			t.Errorf("meta from a FIFO: %q", got)
		}
	})
}

func TestProbeContextUsageFIFO(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	within(t, 5*time.Second, func() {
		if _, err := ContextUsage(p, nil); !errors.Is(err, ErrNotRegular) {
			t.Errorf("err = %v", err)
		}
	})
}

func TestProbeSymlinkTranscriptRefused(t *testing.T) {
	e := newEnv(t)
	secret := filepath.Join(t.TempDir(), "secret.jsonl")
	if err := os.WriteFile(secret, fixture(t, "limit_resets.jsonl"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, e.main); err != nil {
		t.Fatal(err)
	}
	if _, err := e.p.Observe(context.Background(), e.job); err == nil {
		t.Fatal("a symlink transcript must be refused")
	}
	if _, err := ContextUsage(e.main, nil); err == nil {
		t.Fatal("ContextUsage must refuse a symlink")
	}
}

func TestProbeDeviceTranscriptRefused(t *testing.T) {
	f, fi, err := openUntrusted("/dev/null")
	if err == nil {
		f.Close()
		t.Fatalf("device accepted (%v)", fi.Mode())
	}
	if !errors.Is(err, ErrNotRegular) {
		t.Fatalf("err = %v", err)
	}
}

func TestProbeHugeFileReadWithinWindow(t *testing.T) {
	e := newEnv(t)
	e.p.cfg.MaxTail, e.p.cfg.MaxWindow = 64<<10, 512<<10
	var b bytes.Buffer
	b.Write(limitTextLine(ts(10, 0, 0), "You've hit your limit")) // far outside the window
	pad := fmt.Sprintf(`{"type":"summary","pad":%q}`+"\n", strings.Repeat("x", 1000))
	for b.Len() < 3<<20 {
		b.WriteString(pad)
	}
	b.Write(fixture(t, "assistant1.jsonl"))
	appendTo(t, e.main, b.Bytes())
	start := time.Now()
	o := e.observe()
	if o.LimitHit {
		t.Error("an entry outside the read window must not count")
	}
	if !o.LastProgress.Equal(ts(10, 1, 0)) {
		t.Errorf("progress %v", o.LastProgress)
	}
	st := e.p.jobs["job-1"].files[e.main]
	if st.off != int64(b.Len()) {
		t.Errorf("offset %d, size %d", st.off, b.Len())
	}
	if time.Since(start) > 5*time.Second {
		t.Error("too slow")
	}
	// A burst of appended data after the first read is capped too.
	var burst bytes.Buffer
	burst.Write(limitTextLine(ts(10, 5, 0), "You've hit your limit"))
	for burst.Len() < 2<<20 {
		burst.WriteString(pad)
	}
	appendTo(t, e.main, burst.Bytes())
	if o := e.observe(); o.LimitHit {
		t.Error("limit entry before the window of an appended burst must not count")
	}
}

func TestProbeForgedFarResetIsCapped(t *testing.T) {
	e := newEnv(t)
	forged := t0.Add(30 * 24 * time.Hour).Unix()
	line := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"isApiErrorMessage":true,"error":"rate_limit","quotaLimits":{"resetsAt":%d},"message":{"model":"<synthetic>"}}`+"\n",
		t0.Format(time.RFC3339), forged)
	appendTo(t, e.main, []byte(line))
	o := e.observe()
	if !o.LimitHit {
		t.Fatal("limit not seen")
	}
	if want := t0.Add(MaxTranscriptReset); !o.ResetAt.Equal(want) {
		t.Fatalf("reset %v, want capped %v", o.ResetAt, want)
	}
}
