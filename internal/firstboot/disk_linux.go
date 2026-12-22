package firstboot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	dataLabel   = "swapos-data"
	minDiskSize = 1 << 30
	// zeroSpan is how much of the start and of the end of a disk must be zero
	// for the disk to be listed. It covers MBR and both GPT copies and the
	// superblocks and labels that file systems, RAID, LVM, LUKS and ZFS keep
	// there. It is only the cheap check: before mkfs the whole disk is read.
	zeroSpan = 4 << 20
	// verifyChunk is the size of one read of the full verification.
	verifyChunk = 4 << 20
	// The full verification reports at least this often.
	progressStep     = 5 // percent
	progressInterval = 10 * time.Second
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

// diskID is what identifies a disk. It is recorded when the disk is listed and
// compared again before mkfs: a /dev name can move to another disk.
type diskID struct {
	devno string // major:minor
	size  int64
	// The rest is what the kernel offers; any of it may be empty. diskseq
	// changes whenever the name is given to a new disk (Linux 5.15).
	model, serial, devSerial, wwid, devWWID, diskseq string
}

// describe is how the list shows the disk. The strings come from the device, so
// they are quoted: they cannot put control characters on the terminal.
func (id diskID) describe() string {
	model, serial := "unknown", "unknown"
	if id.model != "" {
		model = strconv.QuoteToASCII(id.model)
	}
	for _, v := range []string{id.serial, id.devSerial, id.wwid, id.devWWID} {
		if v != "" {
			serial = strconv.QuoteToASCII(v)
			break
		}
	}
	return fmt.Sprintf("%s, model %s, serial %s", gib(id.size), model, serial)
}

// diskInfo is a whole disk and whether it may be formatted.
type diskInfo struct {
	path   string // /dev/<name>
	id     diskID
	reason string // why it is not offered; "" if it looks blank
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
	id, err := s.checkBlank(ctx, name, d.path)
	d.id = id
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

// identify reads the identity of a disk from sysfs. An attribute that does not
// exist is empty; one that cannot be read is an error.
func (s *system) identify(name string) (diskID, error) {
	var id diskID
	sys := filepath.Join(s.sysBlock, name)
	sectors, err := sysValue(filepath.Join(sys, "size"))
	if err != nil {
		return id, fmt.Errorf("cannot read its size: %w", err)
	}
	n, err := strconv.ParseInt(sectors, 10, 64)
	if err != nil || n < 0 || n > (1<<62)/512 {
		return id, fmt.Errorf("unexpected size %q", sectors)
	}
	id.size = n * 512 // sysfs counts 512-byte sectors whatever the device uses
	id.devno, err = sysValue(filepath.Join(sys, "dev"))
	if err != nil || !devnoRE.MatchString(id.devno) {
		return id, fmt.Errorf("cannot read its device number (%q, %v)", id.devno, err)
	}
	for _, attr := range []struct {
		file string
		to   *string
	}{
		{"device/model", &id.model},
		{"serial", &id.serial}, // virtio-blk
		{"device/serial", &id.devSerial},
		{"wwid", &id.wwid}, // NVMe
		{"device/wwid", &id.devWWID},
		{"diskseq", &id.diskseq},
	} {
		v, err := sysValue(filepath.Join(sys, attr.file))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return id, fmt.Errorf("cannot read %q: %w", attr.file, err)
		}
		*attr.to = v
	}
	return id, nil
}

// sameDisk requires that name is still the disk that was listed.
func (s *system) sameDisk(name string, want diskID) error {
	id, err := s.identify(name)
	if err != nil {
		return err
	}
	if id != want {
		return fmt.Errorf("it is not the disk that was listed: it was %s (%s, sequence %q), now it is %s (%s, sequence %q)",
			want.describe(), want.devno, want.diskseq, id.describe(), id.devno, id.diskseq)
	}
	return nil
}

// checkBlank is the cheap check behind the list: it returns nil for a whole disk
// that is unused and looks blank. Only verifyDisk reads all of it.
func (s *system) checkBlank(ctx context.Context, name, path string) (diskID, error) {
	id, err := s.identify(name)
	if err != nil {
		return id, err
	}
	if err := s.checkUnused(name, path, id); err != nil {
		return id, err
	}
	dev, err := s.openDisk(path, id.devno)
	if err != nil {
		return id, fmt.Errorf("cannot open it exclusively: %w", err)
	}
	defer dev.Close()
	return id, s.checkContents(ctx, dev, path, id.size)
}

// checkUnused looks at what the kernel says about the disk and its use.
func (s *system) checkUnused(name, path string, id diskID) error {
	sys := filepath.Join(s.sysBlock, name)
	// Virtual block devices have no "device" link.
	if _, err := os.Stat(filepath.Join(sys, "device")); err != nil {
		return errors.New("not a disk device")
	}
	for _, attr := range []struct{ file, why string }{
		{"removable", "removable media"},
		{"ro", "read-only"},
	} {
		v, err := sysValue(filepath.Join(sys, attr.file))
		if err != nil {
			return fmt.Errorf("cannot read %q: %w", attr.file, err)
		}
		if v != "0" {
			return errors.New(attr.why)
		}
	}
	if id.size < minDiskSize {
		return errors.New("smaller than 1 GiB")
	}

	entries, err := os.ReadDir(sys)
	if err != nil {
		return fmt.Errorf("cannot list its partitions: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		_, err := os.Lstat(filepath.Join(sys, e.Name(), "partition"))
		if err == nil || strings.HasPrefix(e.Name(), name) {
			return errors.New("has partitions")
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cannot check for partitions: %w", err)
		}
	}
	for _, dir := range []string{"holders", "slaves"} {
		held, err := os.ReadDir(filepath.Join(sys, dir))
		if err != nil {
			return fmt.Errorf("cannot read its %s: %w", dir, err)
		}
		if len(held) > 0 {
			return errors.New("in use by another block device")
		}
	}
	return s.checkNotInUse(id.devno, path)
}

// checkContents looks for data at both ends of the open disk and for known
// signatures.
func (s *system) checkContents(ctx context.Context, dev blockDevice, path string, size int64) error {
	if err := checkEnds(dev, size); err != nil {
		return err
	}
	// Low-level probing by libblkid, which does not open exclusively. Only status
	// 2, "nothing found", passes: 0 is a signature or a partition table, 8 an
	// ambiguous result. Status 2 also stands for a device blkid could not read;
	// checkEnds has just read it.
	out, exit, err := s.run(ctx, nil, toolBlkid, "-p", "-c", "/dev/null", path)
	switch {
	case err != nil:
		return fmt.Errorf("signature probe failed: %w", err)
	case exit == 0:
		return errors.New("has a partition table or a file system, RAID or LVM signature")
	case exit != 2:
		return fmt.Errorf("signature probe was not conclusive (status %d: %s)", exit, bytes.TrimSpace(out))
	}
	return nil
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

// readZeros reads len(buf) bytes at off. They must all be there and be zero.
func readZeros(dev blockDevice, buf, zero []byte, off int64) error {
	n, err := dev.ReadAt(buf, off)
	if n != len(buf) || (err != nil && !errors.Is(err, io.EOF)) {
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return fmt.Errorf("cannot read it at byte %d: %w", off+int64(n), err)
	}
	if !bytes.Equal(buf, zero[:len(buf)]) {
		return fmt.Errorf("not blank: there is data between byte %d and %d", off, off+int64(len(buf))-1)
	}
	return nil
}

// checkEnds reads the start and the end of the disk. It does not depend on any
// tool knowing a format: data that nobody recognises counts too.
func checkEnds(dev blockDevice, size int64) error {
	buf := make([]byte, 64<<10)
	zero := make([]byte, len(buf))
	for _, start := range []int64{0, max(size-zeroSpan, 0)} {
		for off := start; off < min(start+zeroSpan, size); off += int64(len(buf)) {
			if err := readZeros(dev, buf[:min(int64(len(buf)), size-off)], zero, off); err != nil {
				return err
			}
		}
	}
	return nil
}

// readWholeDisk proves that every byte of the disk is zero: "completely blank"
// cannot be told from a part of it. It reports its progress on out, in plain
// lines for serial consoles, and stops when ctx is cancelled.
func readWholeDisk(ctx context.Context, dev blockDevice, size int64, out io.Writer) error {
	buf := make([]byte, verifyChunk)
	zero := make([]byte, verifyChunk)
	reported, last := int64(0), time.Now()
	for off := int64(0); off < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := buf[:min(int64(len(buf)), size-off)]
		if err := readZeros(dev, chunk, zero, off); err != nil {
			return err
		}
		off += int64(len(chunk))
		if pct := int64(float64(off) / float64(size) * 100); pct >= reported+progressStep ||
			time.Since(last) >= progressInterval || off == size {
			reported, last = pct, time.Now()
			fmt.Fprintf(out, "  verified %s of %s (%d%%)\n", gib(off), gib(size), pct)
		}
	}
	// Nothing may follow: the device is as large as the disk that was listed.
	if n, err := dev.ReadAt(make([]byte, 1), size); n != 0 || !errors.Is(err, io.EOF) {
		return fmt.Errorf("it does not end after %d bytes (%v)", size, err)
	}
	fmt.Fprintf(out, "  all %d bytes read: the disk is blank\n", size)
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
	got := devnoOf(uint64(st.Rdev))
	if st.Mode&syscall.S_IFMT != syscall.S_IFBLK || got != devno {
		_ = f.Close()
		return nil, fmt.Errorf("%s is not the block device %s", path, devno)
	}
	return f, nil
}

// devnoOf formats a device number as "major:minor" (see makedev(3)).
func devnoOf(rdev uint64) string {
	major := (rdev>>8)&0xfff | (rdev>>32)&^uint64(0xfff)
	minor := rdev&0xff | (rdev>>12)&^uint64(0xff)
	return fmt.Sprintf("%d:%d", major, minor)
}

// blockDeviceNumber returns the device number of the block device at path.
func blockDeviceNumber(path string) (string, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return "", &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFBLK {
		return "", fmt.Errorf("%s is not a block device", path)
	}
	return devnoOf(uint64(st.Rdev)), nil
}

// checkDataDevice requires that exactly one block device carries the label
// swapos-data and that it is the one mounted as the data volume. fstab mounts by
// label, so with a second such disk it is not known which one is mounted, and the
// saved admin of a foreign disk would get root. Any failed probe is an error.
func (s *system) checkDataDevice(ctx context.Context, m mount) error {
	devs, err := s.labelledDevices(ctx)
	if err != nil {
		return fmt.Errorf("cannot search for the label %s: %w", dataLabel, err)
	}
	if len(devs) != 1 {
		return fmt.Errorf("%d block devices carry the label %s (%s), want exactly one: the settings on %s are not trusted; "+
			"detach or relabel the other disk and reboot", len(devs), dataLabel, strings.Join(devs, ", "), s.dataDir)
	}
	devno, err := s.deviceNumber(devs[0])
	if err != nil {
		return fmt.Errorf("cannot identify %s: %w", devs[0], err)
	}
	if devno != m.devno {
		return fmt.Errorf("%s (%s) carries the label %s, but the volume mounted at %s is device %s: its settings are not trusted",
			devs[0], devno, dataLabel, s.dataDir, m.devno)
	}
	return nil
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

var errNotBlank = errors.New("the disk is not formatted")

var errInterrupted = errors.New("interrupted; nothing was formatted")

// checkNoDataVolume requires that there is no data volume yet.
func (s *system) checkNoDataVolume(ctx context.Context) error {
	if devs, err := s.labelledDevices(ctx); err != nil {
		return fmt.Errorf("cannot search for the label %s: %w", dataLabel, err)
	} else if len(devs) > 0 {
		return fmt.Errorf("%s already carries the label %s", strings.Join(devs, ", "), dataLabel)
	}
	if _, ok, err := s.dataVolume(); err != nil || ok {
		return fmt.Errorf("%s is in use (%v)", s.dataDir, err)
	}
	return nil
}

// verifyDisk holds the disk exclusively (the open fails while it is mounted, used
// as swap or claimed by device mapper or md), reads all of it, and then, still
// holding it, repeats the identity, use and signature checks.
func (s *system) verifyDisk(ctx context.Context, name, path string, want diskID, out io.Writer) error {
	check := func() error {
		if err := s.checkNoDataVolume(ctx); err != nil {
			return err
		}
		if err := s.sameDisk(name, want); err != nil {
			return err
		}
		return s.checkUnused(name, path, want)
	}
	// Before the long read.
	if err := check(); err != nil {
		return err
	}
	dev, err := s.openDisk(path, want.devno)
	if err != nil {
		return fmt.Errorf("cannot open it exclusively: %w", err)
	}
	defer dev.Close()
	if err := s.checkContents(ctx, dev, path, want.size); err != nil {
		return err
	}
	fmt.Fprintf(out, "Reading all of %s to make sure that it is blank. Press Ctrl-C to stop; nothing is formatted then.\n", path)
	if err := readWholeDisk(ctx, dev, want.size, out); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	return s.checkContents(ctx, dev, path, want.size)
}

// formatDisk makes the data volume on the listed disk and mounts it. The whole
// disk must read as zeros, and it must still be the disk that was listed. These
// checks are the only guard of its content: without a terminal mke2fs does not
// look for existing data (it sets CHECK_FS_EXIST only if stdin and stdout are
// terminals), force flag or not. It still refuses a mounted or claimed device,
// which is also why the exclusive handle is closed before it runs.
func (s *system) formatDisk(ctx context.Context, listed diskInfo, out io.Writer) error {
	path := listed.path
	name := filepath.Base(path)
	if path != filepath.Join(s.devDir, name) || !diskNameRE.MatchString(name) || listed.reason != "" {
		return fmt.Errorf("%w: %q was not offered", errNotBlank, path)
	}
	// Ctrl-C is caught only while verifying, so that it ends with a clear
	// message. A second one ends the program at once, also in a hanging read.
	verifyCtx, stop := signal.NotifyContext(ctx, os.Interrupt)
	context.AfterFunc(verifyCtx, stop)
	err := s.verifyDisk(verifyCtx, name, path, listed.id, out)
	interrupted := verifyCtx.Err() != nil // before stop, which cancels it too
	stop()
	if interrupted {
		return errInterrupted
	}
	if err == nil {
		// The last look, directly before mkfs.
		err = s.sameDisk(name, listed.id)
	}
	if err != nil {
		return fmt.Errorf("%w: %s: %w", errNotBlank, path, err)
	}
	// nodiscard: mkfs must not throw away blocks, whatever is on them.
	if err := s.mustRun(ctx, nil, toolMkfs, "-q", "-E", "nodiscard", "-L", dataLabel, path); err != nil {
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
