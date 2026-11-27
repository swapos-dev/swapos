// Package cgroup is a minimal cgroup v2 manager for job process trees
// (ADR-0006 §2, ADR-0004 spike 2).
//
// A job's agent and every tool it spawns live in one cgroup, so the whole tree
// can be limited, measured and killed at once with cgroup.kill. Killing by pid or
// process group is not enough: a tool that setsid()s survives its parent.
//
// The package uses only the standard library and works with CGO_ENABLED=0. The
// delegated parent directory is passed in; it is never discovered here.
package cgroup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ErrNoController means a required controller cannot be enabled in the parent.
var ErrNoController = errors.New("cgroup controller unavailable")

// controllers every job group needs.
var controllers = []string{"cpu", "memory", "io", "pids"}

const cpuPeriod = 100000 // µs, the kernel default period

// Limits are the resource limits of one job group. Zero values mean "no limit".
type Limits struct {
	CPU       float64 // CPU quota in cores, e.g. 2 = two full cores
	MemoryMax uint64  // bytes
	SwapMax   uint64  // bytes; ignored when NoSwap is set
	NoSwap    bool    // memory.swap.max = 0
	PidsMax   uint64
}

// Manager creates groups below Root, a directory delegated to this process.
type Manager struct {
	Root string

	// afterMkdir lets tests populate a fake tree (a real cgroupfs creates the
	// control files itself).
	afterMkdir func(dir string)
}

// Create makes (or reuses) the group Root/name and applies lim.
func (m *Manager) Create(name string, lim Limits) (*Group, error) {
	if err := validName(name); err != nil {
		return nil, err
	}
	if err := m.enableControllers(); err != nil {
		return nil, err
	}
	dir := filepath.Join(m.Root, name)
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("cgroup: create %s: %w", dir, err)
	}
	if m.afterMkdir != nil {
		m.afterMkdir(dir)
	}
	g := &Group{Path: dir}
	if err := g.apply(lim); err != nil {
		return nil, err
	}
	return g, nil
}

// Lookup returns the existing group Root/name, without creating or changing
// anything; ok is false when there is none.
func (m *Manager) Lookup(name string) (g *Group, ok bool, err error) {
	if err := validName(name); err != nil {
		return nil, false, err
	}
	dir := filepath.Join(m.Root, name)
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cgroup: look up %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return nil, false, nil
	}
	return &Group{Path: dir}, true, nil
}

func validName(n string) error {
	if n == "" || n == "." || n == ".." || strings.ContainsAny(n, "/\x00") {
		return fmt.Errorf("cgroup: invalid group name %q", n)
	}
	return nil
}

// enableControllers turns on the job controllers in Root's subtree_control.
func (m *Manager) enableControllers() error {
	path := filepath.Join(m.Root, "cgroup.subtree_control")
	cur, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cgroup: read %s: %w", path, err)
	}
	have := map[string]bool{}
	for _, c := range strings.Fields(string(cur)) {
		have[c] = true
	}
	for _, c := range controllers {
		if have[c] {
			continue
		}
		if err := writeFile(path, "+"+c); err != nil {
			return fmt.Errorf("%w: cannot enable %q in %s: %v", ErrNoController, c, m.Root, err)
		}
	}
	return nil
}

// Group is one job cgroup.
type Group struct {
	Path string
}

func (g *Group) apply(lim Limits) error {
	set := func(file, val string) error {
		if err := writeFile(filepath.Join(g.Path, file), val); err != nil {
			return fmt.Errorf("cgroup: write %s: %w", file, err)
		}
		return nil
	}
	if lim.CPU > 0 {
		quota := int64(lim.CPU * cpuPeriod)
		if quota < 1000 {
			quota = 1000 // kernel minimum
		}
		if err := set("cpu.max", fmt.Sprintf("%d %d", quota, cpuPeriod)); err != nil {
			return err
		}
	}
	if lim.MemoryMax > 0 {
		if err := set("memory.max", strconv.FormatUint(lim.MemoryMax, 10)); err != nil {
			return err
		}
	}
	switch {
	case lim.NoSwap:
		if err := set("memory.swap.max", "0"); err != nil {
			return err
		}
	case lim.SwapMax > 0:
		if err := set("memory.swap.max", strconv.FormatUint(lim.SwapMax, 10)); err != nil {
			return err
		}
	}
	if lim.PidsMax > 0 {
		if err := set("pids.max", strconv.FormatUint(lim.PidsMax, 10)); err != nil {
			return err
		}
	}
	return nil
}

// OpenDir opens the group directory for SysProcAttr.CgroupFD. The caller closes it
// after the child has been started.
func (g *Group) OpenDir() (*os.File, error) {
	return os.OpenFile(g.Path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
}

// AddProc moves pid into the group (fallback when CgroupFD is unavailable).
func (g *Group) AddProc(pid int) error {
	return writeFile(filepath.Join(g.Path, "cgroup.procs"), strconv.Itoa(pid))
}

// Procs lists the pids currently in the group.
func (g *Group) Procs() ([]int, error) {
	b, err := os.ReadFile(filepath.Join(g.Path, "cgroup.procs"))
	if err != nil {
		return nil, err
	}
	return parsePids(string(b)), nil
}

func parsePids(s string) []int {
	var pids []int
	for _, f := range strings.Fields(s) {
		if p, err := strconv.Atoi(f); err == nil && p > 0 {
			pids = append(pids, p)
		}
	}
	return pids
}

// Kill kills every process in the group. It uses cgroup.kill (Linux 5.14+) and
// falls back to SIGKILLing cgroup.procs until the group is empty.
func (g *Group) Kill() error {
	err := writeFile(filepath.Join(g.Path, "cgroup.kill"), "1")
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cgroup: kill: %w", err)
	}
	return g.killByProcs(5 * time.Second)
}

func (g *Group) killByProcs(limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		pids, err := g.Procs()
		if err != nil {
			return fmt.Errorf("cgroup: list procs: %w", err)
		}
		if len(pids) == 0 {
			return nil
		}
		for _, p := range pids {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("cgroup: %d processes survive SIGKILL in %s", len(pids), g.Path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Populated reports whether the group (or a descendant) has live processes.
func (g *Group) Populated() (bool, error) {
	b, err := os.ReadFile(filepath.Join(g.Path, "cgroup.events"))
	if err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(line, "populated "); ok {
				return strings.TrimSpace(v) != "0", nil
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	pids, err := g.Procs()
	if err != nil {
		return false, err
	}
	return len(pids) > 0, nil
}

// WaitEmpty polls until the group has no processes or ctx ends.
func (g *Group) WaitEmpty(ctx context.Context) error {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		p, err := g.Populated()
		if err != nil {
			return err
		}
		if !p {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Stats returns cumulative CPU time (µs) and I/O bytes (read+write, all devices).
func (g *Group) Stats() (cpuUsec, ioBytes uint64, err error) {
	b, err := os.ReadFile(filepath.Join(g.Path, "cpu.stat"))
	if err != nil {
		return 0, 0, err
	}
	cpuUsec, err = parseCPUStat(string(b))
	if err != nil {
		return 0, 0, err
	}
	b, err = os.ReadFile(filepath.Join(g.Path, "io.stat"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return cpuUsec, 0, nil
		}
		return 0, 0, err
	}
	ioBytes, err = parseIOStat(string(b))
	return cpuUsec, ioBytes, err
}

func parseCPUStat(s string) (uint64, error) {
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "usage_usec "); ok {
			return strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		}
	}
	return 0, errors.New("cgroup: usage_usec missing in cpu.stat")
}

// parseIOStat sums rbytes and wbytes over all devices.
func parseIOStat(s string) (uint64, error) {
	var total uint64
	for _, line := range strings.Split(s, "\n") {
		for _, f := range strings.Fields(line) {
			k, v, ok := strings.Cut(f, "=")
			if !ok || (k != "rbytes" && k != "wbytes") {
				continue
			}
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return 0, fmt.Errorf("cgroup: bad io.stat field %q: %w", f, err)
			}
			total += n
		}
	}
	return total, nil
}

// Remove deletes the (empty) group directory. Removing a missing group is not an error.
func (g *Group) Remove() error {
	err := syscall.Rmdir(g.Path)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("cgroup: remove %s: %w", g.Path, err)
}

// writeFile writes s to an existing control file (no creation: a typo or a
// missing controller must fail, not create a regular file).
func writeFile(path, s string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(s); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
