package firstboot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

const (
	dataLabel   = "swapos-data"
	minDiskSize = 1 << 30
	// zeroSpan is how much of the start and of the end of a disk must be zero.
	// It covers MBR and both GPT copies and the superblocks and labels that file
	// systems, RAID, LVM, LUKS and ZFS keep there.
	zeroSpan = 4 << 20
)

// --- Mounts -----------------------------------------------------------------

type mount struct {
	devno   string // major:minor
	root    string // the directory of the file system that is mounted
	point   string
	options []string
	fstype  string
	source  string
	super   []string
}

// unescapeMount undoes the octal escapes of /proc/self/mountinfo.
var unescapeMount = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

func (s *system) mounts() ([]mount, error) {
	raw, err := os.ReadFile(s.mountinfo)
	if err != nil {
		return nil, err
	}
	var out []mount
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		before, after, ok := strings.Cut(line, " - ")
		a, b := strings.Fields(before), strings.Fields(after)
		if !ok || len(a) < 6 || len(b) < 3 {
			return nil, fmt.Errorf("%s: unexpected line %q", s.mountinfo, line)
		}
		out = append(out, mount{
			devno: a[2], root: unescapeMount.Replace(a[3]), point: unescapeMount.Replace(a[4]),
			options: strings.Split(a[5], ","),
			fstype:  b[0], source: unescapeMount.Replace(b[1]), super: strings.Split(b[2], ","),
		})
	}
	return out, nil
}

// mountAt returns the mount that is visible at point: the last one listed.
func mountAt(mounts []mount, point string) (mount, bool) {
	for i := len(mounts) - 1; i >= 0; i-- {
		if mounts[i].point == point {
			return mounts[i], true
		}
	}
	return mount{}, false
}

func has(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// dataVolume reports whether the data volume is mounted. Nothing mounted there is
// (false, nil). Anything mounted there that cannot hold persistent settings (a
// tmpfs, a read-only or bind mount, another file system) is an error: settings
// must never go to a file system that is lost or cannot be written.
func (s *system) dataVolume() (mount, bool, error) {
	mounts, err := s.mounts()
	if err != nil {
		return mount{}, false, err
	}
	m, ok := mountAt(mounts, s.dataDir)
	if !ok {
		return mount{}, false, nil
	}
	rootFS, rootOK := mountAt(mounts, "/")
	switch {
	case m.fstype != "ext4":
		err = fmt.Errorf("%s is a %s file system, not ext4", s.dataDir, m.fstype)
	case !strings.HasPrefix(m.source, s.devDir+"/") || strings.HasPrefix(m.devno, "0:"):
		err = fmt.Errorf("%s is not on a block device (%s)", s.dataDir, m.source)
	case m.root != "/":
		err = fmt.Errorf("%s is a bind mount of a subdirectory", s.dataDir)
	case !rootOK || m.devno == rootFS.devno:
		err = fmt.Errorf("%s is on the same file system as /", s.dataDir)
	case !has(m.options, "rw") || !has(m.super, "rw"):
		err = fmt.Errorf("%s is mounted read-only", s.dataDir)
	}
	if err != nil {
		return m, false, err
	}
	return m, true, nil
}

// --- Blank disks ------------------------------------------------------------

// diskInfo is a whole disk and whether it may be formatted.
type diskInfo struct {
	path   string // /dev/<name>
	size   int64
	reason string // why it is not offered; "" if it is blank
}

var diskNameRE = regexp.MustCompile(`^[a-z][a-z0-9]*$`)

// virtualDisks are name prefixes of devices that are never offered.
var virtualDisks = []string{"loop", "ram", "zram", "dm", "md", "sr", "fd", "nbd"}

// disks inspects every block device in /sys/block. A disk is offered only if
// every probe ran and found it blank: any error is a reason not to offer it.
// There is deliberately no way to override this.
func (s *system) disks(ctx context.Context) ([]diskInfo, error) {
	entries, err := os.ReadDir(s.sysBlock)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		virtual := !diskNameRE.MatchString(name)
		for _, p := range virtualDisks {
			virtual = virtual || strings.HasPrefix(name, p)
		}
		if !virtual {
			names = append(names, name)
		}
	}
	out := make([]diskInfo, 0, len(names))
	for _, name := range names {
		out = append(out, s.inspectDisk(ctx, name))
	}
	return out, nil
}

func (s *system) inspectDisk(ctx context.Context, name string) diskInfo {
	d := diskInfo{path: filepath.Join(s.devDir, name)}
	size, err := s.checkBlank(ctx, name, d.path)
	d.size = size
	if err != nil {
		d.reason = err.Error()
	}
	return d
}

func sysValue(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

var devnoRE = regexp.MustCompile(`^[1-9][0-9]*:[0-9]+$`)

// checkBlank returns nil only for a completely blank, unused whole disk.
func (s *system) checkBlank(ctx context.Context, name, path string) (int64, error) {
	sys := filepath.Join(s.sysBlock, name)
	sectors, err := sysValue(filepath.Join(sys, "size"))
	if err != nil {
		return 0, fmt.Errorf("cannot read its size: %w", err)
	}
	n, err := strconv.ParseInt(sectors, 10, 64)
	if err != nil || n < 0 || n > (1<<62)/512 {
		return 0, fmt.Errorf("unexpected size %q", sectors)
	}
	size := n * 512 // sysfs counts 512-byte sectors whatever the device uses

	// Virtual block devices have no "device" link.
	if _, err := os.Stat(filepath.Join(sys, "device")); err != nil {
		return size, errors.New("not a disk device")
	}
	for _, attr := range []struct{ file, why string }{
		{"removable", "removable media"},
		{"ro", "read-only"},
	} {
		v, err := sysValue(filepath.Join(sys, attr.file))
		if err != nil {
			return size, fmt.Errorf("cannot read %q: %w", attr.file, err)
		}
		if v != "0" {
			return size, errors.New(attr.why)
		}
	}
	if size < minDiskSize {
		return size, errors.New("smaller than 1 GiB")
	}
	devno, err := sysValue(filepath.Join(sys, "dev"))
	if err != nil || !devnoRE.MatchString(devno) {
		return size, fmt.Errorf("cannot read its device number (%q, %v)", devno, err)
	}

	entries, err := os.ReadDir(sys)
	if err != nil {
		return size, fmt.Errorf("cannot list its partitions: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		_, err := os.Lstat(filepath.Join(sys, e.Name(), "partition"))
		if err == nil || strings.HasPrefix(e.Name(), name) {
			return size, errors.New("has partitions")
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return size, fmt.Errorf("cannot check for partitions: %w", err)
		}
	}
	for _, dir := range []string{"holders", "slaves"} {
		held, err := os.ReadDir(filepath.Join(sys, dir))
		if err != nil {
			return size, fmt.Errorf("cannot read its %s: %w", dir, err)
		}
		if len(held) > 0 {
			return size, errors.New("in use by another block device")
		}
	}

	if err := s.checkNotInUse(devno, path); err != nil {
		return size, err
	}
	if err := s.checkZero(path, devno, size); err != nil {
		return size, err
	}
	// Low-level probing by libblkid. Only status 2, "nothing found", passes: 0
	// is a signature or a partition table, 8 an ambiguous result. Status 2 also
	// stands for a device blkid could not read; checkZero has just read it.
	out, exit, err := s.run(ctx, nil, toolBlkid, "-p", "-c", "/dev/null", path)
	switch {
	case err != nil:
		return size, fmt.Errorf("signature probe failed: %w", err)
	case exit == 0:
		return size, errors.New("has a partition table or a file system, RAID or LVM signature")
	case exit != 2:
		return size, fmt.Errorf("signature probe was not conclusive (status %d: %s)", exit, bytes.TrimSpace(out))
	}
	return size, nil
}

// checkNotInUse refuses the disk of /, mounted disks and swap.
func (s *system) checkNotInUse(devno, path string) error {
	mounts, err := s.mounts()
	if err != nil {
		return fmt.Errorf("cannot read the mounts: %w", err)
	}
	rootFS, ok := mountAt(mounts, "/")
	if !ok {
		return errors.New("cannot tell which disk holds /")
	}
	rootDisk, err := s.diskNumberOf(rootFS.devno)
	if err != nil {
		return fmt.Errorf("cannot tell which disk holds /: %w", err)
	}
	if devno == rootDisk {
		return errors.New("holds the root file system")
	}
	for _, m := range mounts {
		if m.devno == devno || m.source == path {
			return errors.New("mounted at " + m.point)
		}
	}
	swaps, err := os.ReadFile(s.swaps)
	if err != nil {
		return fmt.Errorf("cannot read the swap list: %w", err)
	}
	for _, line := range strings.Split(string(swaps), "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == path {
			return errors.New("used as swap")
		}
	}
	return nil
}

// diskNumberOf returns the device number of the whole disk that devno, a disk or
// a partition, belongs to.
func (s *system) diskNumberOf(devno string) (string, error) {
	if !devnoRE.MatchString(devno) {
		// 0:x: a file system without a single block device behind it.
		return "", fmt.Errorf("/ is not on a plain block device (%s)", devno)
	}
	dir, err := filepath.EvalSymlinks(filepath.Join(s.sysDevBlock, devno))
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(dir, "partition")); err == nil {
		dir = filepath.Dir(dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	// A device-mapper or md root would hide the disks below it.
	below, err := os.ReadDir(filepath.Join(dir, "slaves"))
	if err != nil {
		return "", err
	}
	if len(below) > 0 {
		return "", errors.New("/ is on a stacked block device")
	}
	disk, err := sysValue(filepath.Join(dir, "dev"))
	if err != nil || !devnoRE.MatchString(disk) {
		return "", fmt.Errorf("no device number in %s (%v)", dir, err)
	}
	return disk, nil
}

// checkZero reads the start and the end of the disk. It does not depend on any
// tool knowing a format: data that nobody recognises counts too.
func (s *system) checkZero(path, devno string, size int64) error {
	dev, err := s.openDisk(path, devno)
	if err != nil {
		return fmt.Errorf("cannot open it exclusively: %w", err)
	}
	defer dev.Close()
	buf := make([]byte, 64<<10)
	zero := make([]byte, len(buf))
	for _, start := range []int64{0, max(size-zeroSpan, 0)} {
		for off := start; off < min(start+zeroSpan, size); off += int64(len(buf)) {
			chunk := buf[:min(int64(len(buf)), size-off)]
			if n, err := dev.ReadAt(chunk, off); n != len(chunk) {
				return fmt.Errorf("cannot read it: %w", err)
			}
			if !bytes.Equal(chunk, zero[:len(chunk)]) {
				return errors.New("not blank: there is data at its start or end")
			}
		}
	}
	return nil
}

// openBlockDevice opens a block device with O_EXCL, which on Linux fails with
// EBUSY while the device is mounted or claimed (swap, device mapper, md).
func openBlockDevice(path, devno string) (blockDevice, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
		_ = f.Close()
		return nil, err
	}
	// The device number encoding of Linux (see makedev(3)).
	rdev := uint64(st.Rdev)
	major := (rdev>>8)&0xfff | (rdev>>32)&^uint64(0xfff)
	minor := rdev&0xff | (rdev>>12)&^uint64(0xff)
	got := fmt.Sprintf("%d:%d", major, minor)
	if st.Mode&syscall.S_IFMT != syscall.S_IFBLK || got != devno {
		_ = f.Close()
		return nil, fmt.Errorf("%s is not the block device %s", path, devno)
	}
	return f, nil
}

// labelledDevices lists the devices that carry a file system labelled
// swapos-data. An inconclusive search is an error.
func (s *system) labelledDevices(ctx context.Context) ([]string, error) {
	out, exit, err := s.run(ctx, nil, toolBlkid, "-c", "/dev/null", "-t", "LABEL="+dataLabel, "-o", "device")
	if err != nil {
		return nil, err
	}
	devs := strings.Fields(string(out))
	switch {
	case exit == 2 && len(devs) == 0:
		return nil, nil
	case exit == 0 && len(devs) > 0:
		return devs, nil
	}
	return nil, fmt.Errorf("blkid gave status %d and %q", exit, bytes.TrimSpace(out))
}

var errNotBlank = errors.New("the disk is not offered")

// formatDisk makes the data volume on the disk and mounts it. Blankness is
// checked again immediately before mkfs. mkfs.ext4 runs without a force flag and
// with no input, so that if it finds a file system after all, its question gets
// end of file and it stops.
func (s *system) formatDisk(ctx context.Context, path string) error {
	if devs, err := s.labelledDevices(ctx); err != nil {
		return fmt.Errorf("cannot search for the label %s: %w", dataLabel, err)
	} else if len(devs) > 0 {
		return fmt.Errorf("%s already carries the label %s", strings.Join(devs, ", "), dataLabel)
	}
	if _, ok, err := s.dataVolume(); err != nil || ok {
		return fmt.Errorf("%w: %s is in use (%v)", errNotBlank, s.dataDir, err)
	}
	name := filepath.Base(path)
	if path != filepath.Join(s.devDir, name) || !diskNameRE.MatchString(name) {
		return fmt.Errorf("%w: unexpected path %q", errNotBlank, path)
	}
	if d := s.inspectDisk(ctx, name); d.reason != "" {
		return fmt.Errorf("%w: %s: %s", errNotBlank, path, d.reason)
	}
	if err := s.mustRun(ctx, nil, toolMkfs, "-q", "-L", dataLabel, path); err != nil {
		return err
	}
	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return err
	}
	if err := s.mustRun(ctx, nil, toolMount, "-t", "ext4", "-o", "noatime", path, s.dataDir); err != nil {
		return err
	}
	if _, ok, err := s.dataVolume(); err != nil || !ok {
		return fmt.Errorf("%s was formatted, but it is not mounted at %s: %v", path, s.dataDir, err)
	}
	// /var/lib/swapos is private to root (ADR-0014).
	d, err := openDirNoFollow(s.dataDir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := s.chown(d, s.ownerUID, s.ownerGID); err != nil {
		return err
	}
	if err := d.Chmod(0o700); err != nil {
		return err
	}
	return d.Sync()
}

func gib(size int64) string { return fmt.Sprintf("%.1f GiB", float64(size)/(1<<30)) }
