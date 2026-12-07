//go:build linux

package firstboot

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeDisk is a disk of the given size whose bytes are zero except at data.
type fakeDisk struct {
	size    int64
	data    []int64 // offsets of non-zero bytes
	readErr error
	// errAt and shortAt, if not 0, make the read that covers that offset fail or
	// stop there.
	errAt, shortAt int64
	// onRead runs before each read, onClose after each close of a handle.
	onRead  func(off int64)
	onClose func()
	read    int64 // bytes read
	held    bool  // a handle is open
}

// handle is an exclusively opened fakeDisk.
type handle struct{ *fakeDisk }

func (h handle) Close() error {
	h.held = false
	if h.onClose != nil {
		h.onClose()
	}
	return nil
}

func (d *fakeDisk) ReadAt(p []byte, off int64) (int, error) {
	if d.onRead != nil {
		d.onRead(off)
	}
	if d.readErr != nil {
		return 0, d.readErr
	}
	covers := func(at int64) bool { return at != 0 && off <= at && at < off+int64(len(p)) }
	if covers(d.errAt) {
		return 0, errors.New("I/O error")
	}
	n := len(p)
	if off+int64(n) > d.size {
		n = int(max(d.size-off, 0))
	}
	if covers(d.shortAt) {
		n = int(d.shortAt - off)
	}
	d.read += int64(n)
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
	// listed is vdb as the list recorded it, before a test changes the world.
	listed diskInfo
	out    bytes.Buffer // what formatDisk printed
}

// format formats /dev/<name> as if the list had shown it with vdb's identity.
func (w *diskWorld) format(t *testing.T, name string) error {
	t.Helper()
	d := w.listed
	d.path = w.s.devDir + "/" + name
	return w.s.formatDisk(context.Background(), d, &w.out)
}

func (w *diskWorld) vdb() *fakeDisk { return w.disks[filepath.Join(w.s.devDir, "vdb")] }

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
		if d.held {
			return nil, syscall.EBUSY
		}
		d.held = true
		return handle{d}, nil
	}
	w.s.deviceNumber = func(path string) (string, error) {
		return sysValue(filepath.Join(w.s.sysBlock, filepath.Base(path), "dev"))
	}
	w.s.run = func(_ context.Context, stdin []byte, argv ...string) ([]byte, int, error) {
		if stdin != nil {
			t.Errorf("%v got input", argv)
		}
		w.calls = append(w.calls, argv)
		switch {
		case argv[0] == toolBlkid && argv[1] == "-p":
			return nil, w.blkidP, nil
		case argv[0] == toolBlkid:
			return []byte(w.labels), w.labelRC, nil
		case argv[0] == toolMkfs:
			// mke2fs refuses a device that somebody else holds.
			for path, d := range w.disks {
				if d.held {
					t.Errorf("mkfs ran while %s was held", path)
				}
			}
			return []byte("mke2fs says no"), w.mkfsRC, nil
		case argv[0] == toolMount:
			dev, point := argv[len(argv)-2], argv[len(argv)-1]
			f, err := os.OpenFile(w.s.mountinfo, os.O_APPEND|os.O_WRONLY, 0)
			must(t, err)
			defer f.Close()
			_, err = f.WriteString("30 21 254:16 / " + point + " rw,noatime - ext4 " + dev + " rw\n")
			must(t, err)
			w.labels, w.labelRC = dev+"\n", 0
			return nil, 0, nil
		}
		t.Errorf("unexpected command %v", argv)
		return nil, 1, nil
	}
	w.listed = w.s.inspectDisk(context.Background(), "vdb")
	if w.listed.reason != "" {
		t.Fatalf("vdb is not blank: %s", w.listed.reason)
	}
	w.calls, w.vdb().read = nil, 0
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
			if err := w.format(t, "vdb"); err == nil {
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
	must(t, w.format(t, "vdb"))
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
	if want := []string{toolMkfs, "-q", "-E", "nodiscard", "-L", "swapos-data", dev}; !slices.Equal(mkfs, want) {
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
	if err := w.format(t, "vdb"); !errors.Is(err, errNotBlank) {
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
			// With the disk's own identity, as if the list had offered it: the
			// refusal does not come from comparing it with vdb.
			d := w.s.inspectDisk(context.Background(), filepath.Base(c.path))
			d.path, d.reason = w.s.devDir+"/"+c.path, ""
			if c.path == "vdb" {
				d = w.listed
			}
			w.calls = nil
			if err := w.s.formatDisk(context.Background(), d, &w.out); err == nil {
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
	err := w.format(t, "vdb")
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

func TestFormatDiskReadsTheWholeDisk(t *testing.T) {
	w := newDiskWorld(t)
	must(t, w.format(t, "vdb"))
	if size := w.vdb().size; w.vdb().read < size {
		t.Errorf("read %d of %d bytes", w.vdb().read, size)
	}
	// How many progress lines there are depends on the speed of the machine.
	if n := strings.Count(w.out.String(), "  verified "); n < 2 {
		t.Errorf("%d progress lines:\n%s", n, w.out.String())
	}
	for _, want := range []string{"Press Ctrl-C to stop", "(100%)",
		"all " + strconv.FormatInt(2<<30, 10) + " bytes read: the disk is blank"} {
		if !strings.Contains(w.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, w.out.String())
		}
	}
	if w.ran(toolMkfs) != 1 {
		t.Errorf("mkfs ran %d times", w.ran(toolMkfs))
	}
}

func TestFullReadRefusals(t *testing.T) {
	const size = int64(2 << 30)
	cases := map[string]func(d *fakeDisk){
		"data in the middle":  func(d *fakeDisk) { d.data = []int64{size / 2} },
		"after the first end": func(d *fakeDisk) { d.data = []int64{zeroSpan} },
		"before the last end": func(d *fakeDisk) { d.data = []int64{size - zeroSpan - 1} },
		"chunk boundary":      func(d *fakeDisk) { d.data = []int64{100*verifyChunk - 1} },
		"read error":          func(d *fakeDisk) { d.errAt = size / 2 },
		"short read":          func(d *fakeDisk) { d.shortAt = size / 2 },
		"larger than listed":  func(d *fakeDisk) { d.size += 512 },
		"smaller than listed": func(d *fakeDisk) { d.size -= 512 },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel() // reading a whole disk takes a while with -race
			w := newDiskWorld(t)
			change(w.vdb())
			// The cheap checks behind the list do not see any of these.
			if got := w.offered(t); !slices.Equal(got, []string{"vdb"}) && name != "smaller than listed" {
				t.Fatalf("offered %v", got)
			}
			if err := w.format(t, "vdb"); !errors.Is(err, errNotBlank) {
				t.Fatalf("formatDisk = %v", err)
			}
			if w.ran(toolMkfs) != 0 {
				t.Fatal("mkfs ran")
			}
			if w.vdb().held {
				t.Error("the disk is still held")
			}
		})
	}
}

func TestFullReadCanBeInterrupted(t *testing.T) {
	cases := map[string]func(t *testing.T, cancel context.CancelFunc){
		"cancelled": func(_ *testing.T, cancel context.CancelFunc) { cancel() },
		// A real SIGINT: formatDisk catches it while it reads.
		"Ctrl-C": func(t *testing.T, _ context.CancelFunc) {
			must(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
			time.Sleep(500 * time.Millisecond) // delivery is asynchronous
		},
	}
	for name, interrupt := range cases {
		t.Run(name, func(t *testing.T) {
			w := newDiskWorld(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// A SIGINT delivered late must not end the test binary.
			late := make(chan os.Signal, 1)
			signal.Notify(late, os.Interrupt)
			defer signal.Stop(late)
			done := false
			w.vdb().onRead = func(off int64) {
				if off == 1<<30 && !done {
					done = true
					interrupt(t, cancel)
				}
			}
			if err := w.s.formatDisk(ctx, w.listed, &w.out); !errors.Is(err, errInterrupted) {
				t.Fatalf("formatDisk = %v", err)
			}
			// Stopped well before the end of the disk.
			if w.ran(toolMkfs) != 0 || w.vdb().held || w.vdb().read >= w.vdb().size {
				t.Errorf("mkfs ran %d times, held %v, %d bytes read",
					w.ran(toolMkfs), w.vdb().held, w.vdb().read)
			}
		})
	}
}

func TestFormatDiskNeedsTheListedDisk(t *testing.T) {
	attr := func(file, value string) func(t *testing.T, w *diskWorld) {
		return func(t *testing.T, w *diskWorld) {
			write(t, filepath.Join(w.s.sysBlock, "vdb", file), value+"\n", 0o644)
		}
	}
	changes := map[string]func(t *testing.T, w *diskWorld){
		"device number": attr("dev", "254:32"),
		"size":          attr("size", "8388608"),
		"serial":        attr("serial", "other"),
		"device serial": attr("device/serial", "other"),
		"wwid":          attr("wwid", "other"),
		"device wwid":   attr("device/wwid", "other"),
		"model":         attr("device/model", "other"),
		"sequence":      attr("diskseq", "99"),
		"sequence gone": func(t *testing.T, w *diskWorld) {
			must(t, os.Remove(filepath.Join(w.s.sysBlock, "vdb", "diskseq")))
		},
	}
	// When the change happens: after the listing, during the full read, or after
	// the exclusive handle is closed, just before mkfs.
	when := map[string]func(t *testing.T, w *diskWorld, change func()){
		"after the listing": func(_ *testing.T, _ *diskWorld, change func()) { change() },
		"during the read": func(_ *testing.T, w *diskWorld, change func()) {
			w.vdb().onRead = func(off int64) {
				if off == 1<<30 {
					change()
				}
			}
		},
		"after the read": func(_ *testing.T, w *diskWorld, change func()) { w.vdb().onClose = change },
	}
	for name, change := range changes {
		for moment, at := range when {
			t.Run(name+" "+moment, func(t *testing.T) {
				t.Parallel() // reading a whole disk takes a while with -race
				w := newDiskWorld(t)
				attr("diskseq", "7")(t, w)
				w.listed = w.s.inspectDisk(context.Background(), "vdb")
				if w.listed.reason != "" || w.listed.id.diskseq != "7" {
					t.Fatalf("listed %+v", w.listed)
				}
				at(t, w, func() { change(t, w) })
				if err := w.format(t, "vdb"); !errors.Is(err, errNotBlank) {
					t.Fatalf("formatDisk = %v", err)
				}
				if w.ran(toolMkfs) != 0 {
					t.Fatal("mkfs ran")
				}
			})
		}
	}
}

func TestFormatDiskRechecksAfterTheRead(t *testing.T) {
	changes := map[string]func(t *testing.T, w *diskWorld){
		"data written at the start": func(_ *testing.T, w *diskWorld) { w.vdb().data = []int64{1024} },
		"signature":                 func(_ *testing.T, w *diskWorld) { w.blkidP = 0 },
		"mounted": func(t *testing.T, w *diskWorld) {
			write(t, w.s.mountinfo, rootMount+"30 21 254:16 / /mnt rw - ext4 /dev/x rw\n", 0o644)
		},
		"claimed": func(t *testing.T, w *diskWorld) {
			mkdir(t, filepath.Join(w.s.sysBlock, "vdb/holders/dm-0"), 0o755)
		},
		"label appeared": func(_ *testing.T, w *diskWorld) { w.labels, w.labelRC = "/dev/vdc\n", 0 },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			t.Parallel() // reading a whole disk takes a while with -race
			w := newDiskWorld(t)
			done := false
			w.vdb().onRead = func(off int64) {
				if off == 1<<30 && !done {
					done = true
					change(t, w)
				}
			}
			if err := w.format(t, "vdb"); !errors.Is(err, errNotBlank) {
				t.Fatalf("formatDisk = %v", err)
			}
			if !done || w.ran(toolMkfs) != 0 {
				t.Fatalf("changed %v, mkfs ran %d times", done, w.ran(toolMkfs))
			}
		})
	}
}

func TestDiskIdentityInTheList(t *testing.T) {
	w := newDiskWorld(t)
	sys := filepath.Join(w.s.sysBlock, "vdb")
	write(t, filepath.Join(sys, "serial"), "AB12\n", 0o644)
	write(t, filepath.Join(sys, "device/model"), "evil\x1b[2J\u202e\n", 0o644)
	d := w.s.inspectDisk(context.Background(), "vdb")
	if got, want := d.id.describe(), `2.0 GiB, model "evil\x1b[2J\u202e", serial "AB12"`; got != want {
		t.Errorf("describe = %s, want %s", got, want)
	}
	// An attribute that is there but cannot be read: not offered.
	must(t, os.Remove(filepath.Join(sys, "serial")))
	mkdir(t, filepath.Join(sys, "serial"), 0o755)
	if got := w.offered(t); slices.Contains(got, "vdb") {
		t.Errorf("offered %v", got)
	}
}
