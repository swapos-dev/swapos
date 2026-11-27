package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swapos-dev/swapos/internal/api"
	"github.com/swapos-dev/swapos/internal/job"
)

type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestNotifyCLI(t *testing.T) {
	dir, err := os.MkdirTemp("", "swnt")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	st, err := job.Open(filepath.Join(dir, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	bg := context.Background()
	if err := st.Save(bg, &job.Job{ID: "root", State: job.Done}); err != nil {
		t.Fatal(err)
	}
	add := func(detail string) {
		t.Helper()
		if err := st.AddEvents(bg, job.Event{JobID: "root", At: time.Unix(1_800_000_000, 0), Kind: job.EvState, Detail: detail}); err != nil {
			t.Fatal(err)
		}
	}
	// More than one page, so --since has to read on.
	var many []job.Event
	for i := 1; i <= api.MaxNotifications+5; i++ {
		many = append(many, job.Event{JobID: "root", Kind: job.EvState, Detail: fmt.Sprintf("running → done: n%d.", i)})
	}
	if err := st.AddEvents(bg, many...); err != nil {
		t.Fatal(err)
	}
	add("running → failed: \x1b]0;title\x07\nforged line")

	sock := filepath.Join(dir, "d.sock")
	l, err := api.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(bg)
	done := make(chan error, 1)
	go func() {
		done <- api.Serve(ctx, l, api.NewHandler(api.Combine(nil, st), nil, "t", api.WithNotifications(st.Notifications)))
	}()
	defer func() { stop(); <-done }()

	run := func(args ...string) (int, string, string) {
		var o, e bytes.Buffer
		code := runNotify(bg, append(args, "--socket", sock), &o, &e)
		return code, o.String(), e.String()
	}
	code, out, errOut := run("ls")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 0 || len(lines) != api.DefaultNotifications {
		t.Fatalf("ls: %d, %d lines, %s", code, len(lines), errOut)
	}
	last := lines[len(lines)-1]
	if !strings.Contains(last, "root  state  running → failed:") || !strings.Contains(last, "forged line") || strings.ContainsAny(out, "\x1b\x07") {
		t.Fatalf("last line %q", last)
	}
	code, out, errOut = run("ls", "--since", "0")
	if n := strings.Count(out, "\n"); code != 0 || n != api.MaxNotifications+6 || !strings.HasPrefix(out, "1  ") {
		t.Fatalf("since 0: %d, %d lines, %s", code, n, errOut)
	}
	code, out, _ = run("ls", "--since", fmt.Sprint(api.MaxNotifications+5))
	if code != 0 || strings.Count(out, "\n") != 1 {
		t.Fatalf("since last-1: %d %q", code, out)
	}

	// --follow prints new notifications until it is interrupted.
	old := followEvery
	followEvery = 10 * time.Millisecond
	defer func() { followEvery = old }()
	fctx, fstop := context.WithCancel(bg)
	var fout safeBuf
	fdone := make(chan int, 1)
	go func() {
		fdone <- runNotify(fctx, []string{"ls", "--follow", "--since", fmt.Sprint(api.MaxNotifications + 6), "--socket", sock}, &fout, &fout)
	}()
	time.Sleep(50 * time.Millisecond)
	add("running → overrun: later")
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(fout.String(), "later"); {
		if time.Now().After(deadline) {
			t.Fatalf("follow saw nothing: %q", fout.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	fstop()
	if code := <-fdone; code != 0 || strings.Count(fout.String(), "\n") != 1 {
		t.Fatalf("follow: %d %q", code, fout.String())
	}

	for _, args := range [][]string{{}, {"rm"}, {"ls", "extra"}, {"ls", "--since", "-3"}, {"ls", "--since", "x"}} {
		var o, e bytes.Buffer
		if code := runNotify(bg, args, &o, &e); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	var o, e bytes.Buffer
	if code := runNotify(bg, []string{"ls", "--socket", filepath.Join(dir, "no.sock")}, &o, &e); code != 1 || !strings.Contains(e.String(), "cannot reach") {
		t.Errorf("no daemon: %d %s", code, e.String())
	}
}
