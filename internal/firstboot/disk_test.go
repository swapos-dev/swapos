//go:build linux

package firstboot

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// fakeDisk is a disk of the given size whose bytes are zero except at data.
type fakeDisk struct {
	size    int64
	data    []int64 // offsets of non-zero bytes
	readErr error
}

func (d *fakeDisk) ReadAt(p []byte, off int64) (int, error) {
	if d.readErr != nil {
		return 0, d.readErr
	}
	n := len(p)
	if off+int64(n) > d.size {
		n = int(d.size - off)
	}
	clear(p)
	for _, o := range d.data {
		if o >= off && o < off+int64(n) {
			p[o-off] = 1
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (d *fakeDisk) Close() error { return nil }

const (
	rootMount = "21 1 254:1 / / ro,relatime - ext4 /dev/vda1 ro\n"
	procMount = "22 21 0:5 / /proc rw - proc proc rw\n"
)

// diskWorld is a machine with the root disk vda (partitioned) and one blank
// 2 GiB disk vdb. blkid and mkfs are fakes.
type diskWorld struct {
	s       *system
	disks   map[string]*fakeDisk
	calls   [][]string
	blkidP  int    // exit status of blkid -p
	labels  string // devices that blkid -t prints
	labelRC int
	mkfsRC  int
	openErr error
	// onProbe runs at every blkid -p, to change the world between two probes.
	onProbe func()
}

func (w *diskWorld) addDisk(t *testing.T, name, devno string, size int64) {
	t.Helper()
	dir := filepath.Join(w.s.sysBlock, name)
	write(t, filepath.Join(dir, "size"), strconv.FormatInt(size/512, 10)+"\n", 0o644)
	write(t, filepath.Join(dir, "removable"), "0\n", 0o644)
	write(t, filepath.Join(dir, "ro"), "0\n", 0o644)
	write(t, filepath.Join(dir, "dev"), devno+"\n", 0o644)
	for _, sub := range []string{"device", "holders", "slaves", "queue"} {
		mkdir(t, filepath.Join(dir, sub), 0o755)
	}
	must(t, os.Symlink(dir, filepath.Join(w.s.sysDevBlock, devno)))
	w.disks[filepath.Join(w.s.devDir, name)] = &fakeDisk{size: size}
}

func newDiskWorld(t *testing.T) *diskWorld {
	t.Helper()
	w := &diskWorld{s: testSystem(t), disks: map[string]*fakeDisk{}, blkidP: 2, labelRC: 2}
	w.addDisk(t, "vda", "254:0", 2<<30)
	part := filepath.Join(w.s.sysBlock, "vda", "vda1")
	write(t, filepath.Join(part, "partition"), "1\n", 0o644)
	write(t, filepath.Join(part, "dev"), "254:1\n", 0o644)
	must(t, os.Symlink(part, filepath.Join(w.s.sysDevBlock, "254:1")))
	w.addDisk(t, "vdb", "254:16", 2<<30)
	write(t, w.s.mountinfo, rootMount+procMount, 0o644)
	write(t, w.s.swaps, "Filename Type Size Used Priority\n", 0o644)

	w.s.openDisk = func(path, _ string) (blockDevice, error) {
		if w.openErr != nil {
			return nil, w.openErr
		}
		d, ok := w.disks[path]
		if !ok {
			return nil, os.ErrNotExist
		}
		return d, nil
	}
	w.s.run = func(_ context.Context, stdin []byte, argv ...string) ([]byte, int, error) {
		if stdin != nil {
			t.Errorf("%v got input", argv)
		}
		w.calls = append(w.calls, argv)
		switch {
		case argv[0] == toolBlkid && argv[1] == "-p":
			if w.onProbe != nil {
				w.onProbe()
			}
			return nil, w.blkidP, nil
		case argv[0] == toolBlkid:
			return []byte(w.labels), w.labelRC, nil
		case argv[0] == toolMkfs:
			return []byte("mke2fs says no"), w.mkfsRC, nil
		case argv[0] == toolMount:
			dev, point := argv[len(argv)-2], argv[len(argv)-1]
			f, err := os.OpenFile(w.s.mountinfo, os.O_APPEND|os.O_WRONLY, 0)
			must(t, err)
			defer f.Close()
			_, err = f.WriteString("30 21 254:16 / " + point + " rw,noatime - ext4 " + dev + " rw\n")
			must(t, err)
			return nil, 0, nil
		}
		t.Errorf("unexpected command %v", argv)
		return nil, 1, nil
	}
	return w
}

func (w *diskWorld) offered(t *testing.T) []string {
	t.Helper()
	disks, err := w.s.disks(context.Background())
	must(t, err)
	var out []string
	for _, d := range disks {
		if d.reason == "" {
			out = append(out, filepath.Base(d.path))
		}
	}
	return out
}

func (w *diskWorld) ran(tool string) (n int) {
	for _, c := range w.calls {
		if c[0] == tool {
			n++
		}
	}
	return n
}

func TestOnlyTheBlankDiskIsOffered(t *testing.T) {
	w := newDiskWorld(t)
	if got := w.offered(t); !slices.Equal(got, []string{"vdb"}) {
		t.Fatalf("offered %v, want vdb only", got)
	}
}

func TestDiskRefusals(t *testing.T) {
	vdb := func(w *diskWorld, f string) string { return filepath.Join(w.s.sysBlock, "vdb", f) }
	disk := func(w *diskWorld) *fakeDisk { return w.disks[filepath.Join(w.s.devDir, "vdb")] }
	cases := map[string]func(t *testing.T, w *diskWorld){
		"removable":         func(t *testing.T, w *diskWorld) { write(t, vdb(w, "removable"), "1\n", 0o644) },
		"read-only":         func(t *testing.T, w *diskWorld) { write(t, vdb(w, "ro"), "1\n", 0o644) },
		"no removable file": func(t *testing.T, w *diskWorld) { must(t, os.Remove(vdb(w, "removable"))) },
		"no ro file":        func(t *testing.T, w *diskWorld) { must(t, os.Remove(vdb(w, "ro"))) },
		"no size":           func(t *testing.T, w *diskWorld) { must(t, os.Remove(vdb(w, "size"))) },
		"bad size":          func(t *testing.T, w *diskWorld) { write(t, vdb(w, "size"), "many\n", 0o644) },
		"too small":         func(t *testing.T, w *diskWorld) { write(t, vdb(w, "size"), "2097151\n", 0o644) },
		"virtual device":    func(t *testing.T, w *diskWorld) { must(t, os.Remove(vdb(w, "device"))) },
		"no device number":  func(t *testing.T, w *diskWorld) { must(t, os.Remove(vdb(w, "dev"))) },
		"partition":         func(t *testing.T, w *diskWorld) { write(t, vdb(w, "vdb1/partition"), "1\n", 0o644) },
		"holder":            func(t *testing.T, w *diskWorld) { mkdir(t, vdb(w, "holders/dm-0"), 0o755) },
		"slave":             func(t *testing.T, w *diskWorld) { mkdir(t, vdb(w, "slaves/vdc"), 0o755) },
		"no holders":        func(t *testing.T, w *diskWorld) { must(t, os.Remove(vdb(w, "holders"))) },
		"no slaves":         func(t *testing.T, w *diskWorld) { must(t, os.Remove(vdb(w, "slaves"))) },
		"mounted, by number": func(t *testing.T, w *diskWorld) {
			write(t, w.s.mountinfo, rootMount+"30 21 254:16 / /mnt rw - ext4 /dev/other rw\n", 0o644)
		},
		"mounted, by source": func(t *testing.T, w *diskWorld) {
			write(t, w.s.mountinfo, rootMount+"30 21 0:40 / /mnt rw - btrfs "+w.s.devDir+"/vdb rw\n", 0o644)
		},
		"holds /": func(t *testing.T, w *diskWorld) {
			write(t, w.s.mountinfo, "21 1 254:16 / / rw - ext4 /dev/root rw\n", 0o644)
		},
		"swap": func(t *testing.T, w *diskWorld) {
			write(t, w.s.swaps, "Filename Type\n"+w.s.devDir+"/vdb partition 1 0 -1\n", 0o644)
		},
		"no swap list":    func(t *testing.T, w *diskWorld) { must(t, os.Remove(w.s.swaps)) },
		"no mount table":  func(t *testing.T, w *diskWorld) { must(t, os.Remove(w.s.mountinfo)) },
		"odd mount table": func(t *testing.T, w *diskWorld) { write(t, w.s.mountinfo, "garbage\n", 0o644) },
		"unknown root disk": func(t *testing.T, w *diskWorld) {
			write(t, w.s.mountinfo, "21 1 0:19 / / rw - overlay overlay rw\n", 0o644)
		},
		"root disk not in sysfs": func(t *testing.T, w *diskWorld) {
			must(t, os.Remove(filepath.Join(w.s.sysDevBlock, "254:1")))
		},
		"stacked root":  func(t *testing.T, w *diskWorld) { mkdir(t, filepath.Join(w.s.sysBlock, "vda/slaves/vdc"), 0o755) },
		"no root mount": func(t *testing.T, w *diskWorld) { write(t, w.s.mountinfo, procMount, 0o644) },
		"cannot open":   func(_ *testing.T, w *diskWorld) { w.openErr = errors.New("busy") },
		"read error":    func(_ *testing.T, w *diskWorld) { disk(w).readErr = errors.New("I/O error") },
		"short disk":    func(_ *testing.T, w *diskWorld) { disk(w).size = 1 << 20 },
		"MBR":           func(_ *testing.T, w *diskWorld) { disk(w).data = []int64{510} },
		"btrfs offset":  func(_ *testing.T, w *diskWorld) { disk(w).data = []int64{64 << 10} },
		"end of start":  func(_ *testing.T, w *diskWorld) { disk(w).data = []int64{zeroSpan - 1} },
		"start of end":  func(_ *testing.T, w *diskWorld) { disk(w).data = []int64{2<<30 - zeroSpan} },
		"last byte":     func(_ *testing.T, w *diskWorld) { disk(w).data = []int64{2<<30 - 1} },
		"signature":     func(_ *testing.T, w *diskWorld) { w.blkidP = 0 },
		"ambiguous":     func(_ *testing.T, w *diskWorld) { w.blkidP = 8 },
		"usage error":   func(_ *testing.T, w *diskWorld) { w.blkidP = 4 },
		"killed probe": func(_ *testing.T, w *diskWorld) {
			w.s.run = func(context.Context, []byte, ...string) ([]byte, int, error) {
				return nil, -1, errors.New("signal: killed")
			}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			w := newDiskWorld(t)
			change(t, w)
			if got := w.offered(t); slices.Contains(got, "vdb") {
				t.Fatalf("offered %v", got)
			}
			if err := w.s.formatDisk(context.Background(), w.s.devDir+"/vdb"); err == nil {
				t.Error("formatDisk succeeded")
			}
			if w.ran(toolMkfs) != 0 {
				t.Error("mkfs ran")
			}
		})
	}
}

func TestVirtualNamesAreSkipped(t *testing.T) {
	w := newDiskWorld(t)
	for i, name := range []string{"loop0", "ram0", "zram0", "dm-0", "md0", "sr0", "fd0", "nbd0"} {
		w.addDisk(t, name, "7:"+strconv.Itoa(i), 2<<30)
	}
	if got := w.offered(t); !slices.Equal(got, []string{"vdb"}) {
		t.Fatalf("offered %v", got)
	}
}

func TestFormatDisk(t *testing.T) {
	w := newDiskWorld(t)
	dev := w.s.devDir + "/vdb"
	must(t, w.s.formatDisk(context.Background(), dev))
	var mkfs []string
	probed := false
	for _, c := range w.calls {
		switch {
		case c[0] == toolBlkid && c[1] == "-p" && c[len(c)-1] == dev:
			probed = true
		case c[0] == toolMkfs:
			mkfs = c
			if !probed {
				t.Error("mkfs ran before the probe")
			}
		}
	}
	if want := []string{toolMkfs, "-q", "-L", "swapos-data", dev}; !slices.Equal(mkfs, want) {
		t.Errorf("mkfs argv %q, want %q (no force flag)", mkfs, want)
	}
	fi, err := os.Stat(w.s.dataDir)
	must(t, err)
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("data volume mode %04o, want 0700", fi.Mode().Perm())
	}
	if _, ok, err := w.s.dataVolume(); !ok || err != nil {
		t.Errorf("dataVolume = %v, %v", ok, err)
	}
}

func TestFormatDiskRechecksJustBeforeMkfs(t *testing.T) {
	w := newDiskWorld(t)
	if got := w.offered(t); !slices.Equal(got, []string{"vdb"}) {
		t.Fatalf("offered %v", got)
	}
	// Something writes to the disk between the listing and the confirmation.
	w.disks[w.s.devDir+"/vdb"].data = []int64{1024}
	if err := w.s.formatDisk(context.Background(), w.s.devDir+"/vdb"); !errors.Is(err, errNotBlank) {
		t.Fatalf("formatDisk = %v", err)
	}
	if w.ran(toolMkfs) != 0 {
		t.Fatal("mkfs ran")
	}
}

func TestFormatDiskRefusals(t *testing.T) {
	cases := map[string]struct {
		path  string
		setup func(w *diskWorld)
	}{
		"label exists":     {"vdb", func(w *diskWorld) { w.labels, w.labelRC = "/dev/vdc\n", 0 }},
		"label search bad": {"vdb", func(w *diskWorld) { w.labelRC = 4 }},
		"label unclear":    {"vdb", func(w *diskWorld) { w.labelRC = 0 }},
		"root disk":        {"vda", func(*diskWorld) {}},
		"partition":        {"vda1", func(*diskWorld) {}},
		"unknown":          {"vdz", func(*diskWorld) {}},
		"relative":         {"../dev/vdb", func(*diskWorld) {}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newDiskWorld(t)
			c.setup(w)
			if err := w.s.formatDisk(context.Background(), w.s.devDir+"/"+c.path); err == nil {
				t.Fatal("formatDisk succeeded")
			}
			if w.ran(toolMkfs) != 0 {
				t.Fatal("mkfs ran")
			}
		})
	}
}

func TestFormatDiskStopsWhenMkfsFails(t *testing.T) {
	w := newDiskWorld(t)
	w.mkfsRC = 1
	err := w.s.formatDisk(context.Background(), w.s.devDir+"/vdb")
	if err == nil || !strings.Contains(err.Error(), "mke2fs says no") {
		t.Fatalf("formatDisk = %v", err)
	}
	if w.ran(toolMount) != 0 {
		t.Fatal("mount ran")
	}
}

func TestDataVolume(t *testing.T) {
	s := testSystem(t)
	line := func(devno, root, opts, fstype, source, super string) string {
		return "30 21 " + devno + " " + root + " " + s.dataDir + " " + opts + " shared:1 - " +
			fstype + " " + source + " " + super + "\n"
	}
	dev := s.devDir + "/vdb"
	good := line("254:16", "/", "rw,noatime", "ext4", dev, "rw")
	cases := []struct {
		name, table string
		ok, wantErr bool
	}{
		{"not mounted", "", false, false},
		{"mounted", good, true, false},
		{"tmpfs", line("0:30", "/", "rw", "tmpfs", "tmpfs", "rw"), false, true},
		{"overlay", line("0:31", "/", "rw", "overlay", "overlay", "rw"), false, true},
		{"read-only mount", line("254:16", "/", "ro", "ext4", dev, "rw"), false, true},
		{"read-only file system", line("254:16", "/", "rw", "ext4", dev, "ro"), false, true},
		{"bind of a directory", line("254:16", "/sub", "rw", "ext4", dev, "rw"), false, true},
		{"same as root", line("254:1", "/", "rw", "ext4", s.devDir+"/vda1", "rw"), false, true},
		{"no device", line("0:9", "/", "rw", "ext4", "none", "rw"), false, true},
		{"covered by a tmpfs", good + line("0:30", "/", "rw", "tmpfs", "tmpfs", "rw"), false, true},
	}
	for _, c := range cases {
		write(t, s.mountinfo, rootMount+c.table, 0o644)
		_, ok, err := s.dataVolume()
		if ok != c.ok || (err != nil) != c.wantErr {
			t.Errorf("%s: dataVolume = %v, %v", c.name, ok, err)
		}
	}
}
