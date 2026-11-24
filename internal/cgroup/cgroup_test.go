package cgroup

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// fakeRoot returns a Manager over a temp dir that mimics a delegated cgroup.
func fakeRoot(t *testing.T, subtree string) *Manager {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), []byte(subtree), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Manager{Root: root, afterMkdir: func(dir string) {
		for _, f := range []string{"cpu.max", "memory.max", "memory.swap.max", "pids.max", "cgroup.procs", "cpu.stat", "io.stat", "cgroup.events"} {
			if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCreateWritesLimits(t *testing.T) {
	m := fakeRoot(t, "cpu")
	g, err := m.Create("job1", Limits{CPU: 1.5, MemoryMax: 1 << 30, NoSwap: true, PidsMax: 512})
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		"cpu.max":         "150000 100000",
		"memory.max":      "1073741824",
		"memory.swap.max": "0",
		"pids.max":        "512",
	} {
		if got := read(t, filepath.Join(g.Path, file)); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	// "cpu" was already enabled; the fake file keeps the last write.
	if got := read(t, filepath.Join(m.Root, "cgroup.subtree_control")); got != "+pids" {
		t.Errorf("subtree_control last write = %q", got)
	}
}

func TestCreateIdempotentAndZeroLimitsUntouched(t *testing.T) {
	m := fakeRoot(t, "cpu memory io pids")
	if _, err := m.Create("a", Limits{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create("a", Limits{SwapMax: 4096}); err != nil {
		t.Fatalf("second create: %v", err)
	}
	if got := read(t, filepath.Join(m.Root, "a", "memory.swap.max")); got != "4096" {
		t.Errorf("swap = %q", got)
	}
	if got := read(t, filepath.Join(m.Root, "a", "cpu.max")); got != "" {
		t.Errorf("cpu.max written without a limit: %q", got)
	}
}

func TestCreateRejectsBadNames(t *testing.T) {
	m := fakeRoot(t, "cpu memory io pids")
	for _, n := range []string{"", ".", "..", "a/b", "../x"} {
		if _, err := m.Create(n, Limits{}); err == nil {
			t.Errorf("name %q accepted", n)
		}
	}
}

func TestEnableControllersFailure(t *testing.T) {
	m := &Manager{Root: t.TempDir()} // no cgroup.subtree_control at all
	if _, err := m.Create("x", Limits{}); err == nil {
		t.Fatal("expected error")
	}
}

func TestParse(t *testing.T) {
	cpu, err := parseCPUStat("usage_usec 1234\nuser_usec 1000\nsystem_usec 234\n")
	if err != nil || cpu != 1234 {
		t.Fatalf("cpu = %d, %v", cpu, err)
	}
	if _, err := parseCPUStat("user_usec 1\n"); err == nil {
		t.Error("missing usage_usec accepted")
	}
	io, err := parseIOStat("8:0 rbytes=100 wbytes=50 rios=1 wios=2 dbytes=0 dios=0\n259:1 rbytes=1 wbytes=2\n")
	if err != nil || io != 153 {
		t.Fatalf("io = %d, %v", io, err)
	}
	if v, _ := parseIOStat(""); v != 0 {
		t.Errorf("empty io.stat = %d", v)
	}
	if got := parsePids("12\n34\nx\n0\n"); len(got) != 2 || got[0] != 12 || got[1] != 34 {
		t.Errorf("pids = %v", got)
	}
}

func TestStatsPopulatedAndWait(t *testing.T) {
	m := fakeRoot(t, "cpu memory io pids")
	g, err := m.Create("s", Limits{})
	if err != nil {
		t.Fatal(err)
	}
	must := func(name, s string) {
		if err := os.WriteFile(filepath.Join(g.Path, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must("cpu.stat", "usage_usec 77\n")
	must("io.stat", "8:0 rbytes=10 wbytes=5\n")
	cpu, io, err := g.Stats()
	if err != nil || cpu != 77 || io != 15 {
		t.Fatalf("stats = %d %d %v", cpu, io, err)
	}
	must("cgroup.events", "populated 1\nfrozen 0\n")
	if p, err := g.Populated(); err != nil || !p {
		t.Fatalf("populated = %v %v", p, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := g.WaitEmpty(ctx); err == nil {
		t.Fatal("WaitEmpty returned while populated")
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		must("cgroup.events", "populated 0\nfrozen 0\n")
	}()
	if err := g.WaitEmpty(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestPopulatedFallsBackToProcs(t *testing.T) {
	g := &Group{Path: t.TempDir()}
	if err := os.WriteFile(filepath.Join(g.Path, "cgroup.procs"), []byte("5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p, err := g.Populated(); err != nil || !p {
		t.Fatalf("populated = %v %v", p, err)
	}
}

func TestKillWritesCgroupKill(t *testing.T) {
	g := &Group{Path: t.TempDir()}
	if err := os.WriteFile(filepath.Join(g.Path, "cgroup.kill"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := g.Kill(); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(g.Path, "cgroup.kill")); got != "1" {
		t.Errorf("cgroup.kill = %q", got)
	}
}

// Without cgroup.kill (kernel < 5.14) Kill SIGKILLs the pids in cgroup.procs.
func TestKillFallback(t *testing.T) {
	cmd := exec.Command("sleep", "300")
	if err := cmd.Start(); err != nil {
		t.Skip("no sleep binary")
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	g := &Group{Path: t.TempDir()}
	procs := filepath.Join(g.Path, "cgroup.procs")
	if err := os.WriteFile(procs, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Empty the fake procs file once the child is gone, as a real cgroup would.
	go func() {
		<-done
		_ = os.WriteFile(procs, nil, 0o644)
	}()
	if err := g.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("child survived")
	}
}

func TestRemove(t *testing.T) {
	g := &Group{Path: filepath.Join(t.TempDir(), "gone")}
	if err := g.Remove(); err != nil {
		t.Fatalf("missing group: %v", err)
	}
	if err := os.Mkdir(g.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := g.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(g.Path); !os.IsNotExist(err) {
		t.Errorf("group still there: %v", err)
	}
}

func TestOpenDir(t *testing.T) {
	g := &Group{Path: t.TempDir()}
	f, err := g.OpenDir()
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
}
