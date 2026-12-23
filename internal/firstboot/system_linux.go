package firstboot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Absolute paths of the tools in the Alpine image (image/alpine/configure.sh
// checks them at build time). blkid must be the util-linux one: busybox blkid has
// no low-level probing.
const (
	toolBlkid   = "/sbin/blkid"
	toolMkfs    = "/sbin/mkfs.ext4"
	toolMount   = "/bin/mount"
	toolAdduser = "/usr/sbin/adduser"
	toolChpass  = "/usr/sbin/chpasswd"
	toolDoas    = "/usr/bin/doas"
)

const (
	cmdTimeout  = time.Minute
	mkfsTimeout = 30 * time.Minute
)

// runFunc runs a program with an argument vector (never through a shell). With a
// nil stdin the program reads /dev/null: it must never eat the answers piped to
// the wizard. exit is the exit
// status; err is set only when the program did not run to completion.
type runFunc func(ctx context.Context, stdin []byte, argv ...string) (out []byte, exit int, err error)

// blockDevice is an open disk.
type blockDevice interface {
	io.ReaderAt
	io.Closer
}

// system is everything firstboot touches outside its own memory. Tests replace
// the paths with temporary directories and the functions with fakes.
type system struct {
	dataDir     string // the data volume's mount point
	passwd      string
	group       string
	shadow      string
	mountinfo   string
	swaps       string
	sysBlock    string // /sys/block
	sysDevBlock string // /sys/dev/block
	devDir      string
	homeBase    string
	doasDir     string
	// accountsFile is where swaposd reads the account policy.
	accountsFile string
	secretDir    string // where the key file of the tailnet step is made; empty = /run

	ownerUID int // who must own the config and the doas rule: root
	ownerGID int

	run runFunc
	// openDisk opens the block device exclusively and checks that the node is
	// the device major:minor.
	openDisk func(path, devno string) (blockDevice, error)
	// deviceNumber returns major:minor of the block device at path.
	deviceNumber func(path string) (string, error)
	// chown changes the owner of an open file.
	chown func(f *os.File, uid, gid int) error
	// fileOwner returns the owner of a file.
	fileOwner func(fi fs.FileInfo) (uid int, ok bool)
}

func defaultSystem() *system {
	return &system{
		dataDir:      "/var/lib/swapos",
		passwd:       "/etc/passwd",
		group:        "/etc/group",
		shadow:       "/etc/shadow",
		mountinfo:    "/proc/self/mountinfo",
		swaps:        "/proc/swaps",
		sysBlock:     "/sys/block",
		sysDevBlock:  "/sys/dev/block",
		devDir:       "/dev",
		homeBase:     "/home",
		doasDir:      "/etc/doas.d",
		accountsFile: "/etc/swapos/accounts.yaml", // daemon.DefaultAccountsFile
		run:          runCommand,
		openDisk:     openBlockDevice,
		deviceNumber: blockDeviceNumber,
		chown:        func(f *os.File, uid, gid int) error { return f.Chown(uid, gid) },
		fileOwner:    statOwner,
	}
}

func statOwner(fi fs.FileInfo) (int, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

func runCommand(ctx context.Context, stdin []byte, argv ...string) ([]byte, int, error) {
	timeout := cmdTimeout
	if argv[0] == toolMkfs {
		timeout = mkfsTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	cmd.Dir = "/"
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if ctx.Err() != nil {
		return out.Bytes(), -1, fmt.Errorf("%s: %w", argv[0], ctx.Err())
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.Exited() {
		if ee.ExitCode() != 0 && errOut.Len() > 0 {
			out.Write(errOut.Bytes())
		}
		return out.Bytes(), ee.ExitCode(), nil
	}
	if err != nil {
		return out.Bytes(), -1, fmt.Errorf("%s: %w", argv[0], err)
	}
	return out.Bytes(), 0, nil
}

// mustRun runs a tool that has to succeed.
func (s *system) mustRun(ctx context.Context, stdin []byte, argv ...string) error {
	out, exit, err := s.run(ctx, stdin, argv...)
	if err != nil {
		return err
	}
	if exit != 0 {
		return fmt.Errorf("%s failed with status %d: %s", argv[0], exit, bytes.TrimSpace(out))
	}
	return nil
}

// checkRootOnly requires that fi belongs to the expected owner and that nobody
// else can write it.
func (s *system) checkRootOnly(name string, fi fs.FileInfo) error {
	uid, ok := s.fileOwner(fi)
	if !ok || uid != s.ownerUID {
		return fmt.Errorf("%s is not owned by uid %d", name, s.ownerUID)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by group or others (mode %04o)", name, fi.Mode().Perm())
	}
	return nil
}
