package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/swapos-dev/swapos/internal/api"
)

// cgroupMount is where cgroup v2 is mounted when /proc/self/mountinfo does not
// say otherwise.
const cgroupMount = "/sys/fs/cgroup"

// cgroupRelPath turns the directory of the job cgroups (cgroup_root, an
// absolute path in the cgroup2 mount) into the path /proc/<pid>/cgroup shows for
// it: relative to the cgroup namespace root, e.g. "/swapos". mountinfo is the
// content of /proc/self/mountinfo.
func cgroupRelPath(root, mountinfo string) string {
	mp, mroot := cgroupMount, "/"
	best := -1
	sc := bufio.NewScanner(strings.NewReader(mountinfo))
	for sc.Scan() {
		// id parent major:minor root mountpoint options [optional…] - fstype source superopts
		f := strings.Fields(sc.Text())
		sep := -1
		for i, x := range f {
			if x == "-" {
				sep = i
				break
			}
		}
		if sep < 6 || sep+1 >= len(f) || f[sep+1] != "cgroup2" {
			continue
		}
		m := unescapeMount(f[4])
		if (root == m || strings.HasPrefix(root, strings.TrimRight(m, "/")+"/")) && len(m) > best {
			mp, mroot, best = m, unescapeMount(f[3]), len(m)
		}
	}
	rel := strings.TrimPrefix(root, strings.TrimRight(mp, "/"))
	return filepath.Join("/", mroot, rel)
}

// unescapeMount decodes the \040-style escapes of mountinfo paths.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			n := 0
			ok := true
			for _, c := range s[i+1 : i+4] {
				if c < '0' || c > '7' {
					ok = false
					break
				}
				n = n*8 + int(c-'0')
			}
			if ok {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// jobSocketServer is the job socket of a running daemon.
type jobSocketServer struct {
	path string
	ln   net.Listener
	done chan error
}

// startJobSocket opens cfg's job socket and serves h on it, identifying every
// caller by its cgroup below cgroupRoot ("" = no cgroups: nobody is identified).
// With iso set (a job user) the directory is root:<job gid> 0750, /run/swapos
// (the directory above) 0711 when it holds the admin socket, and the socket
// 0660 root:<job gid>. Without, the directory is 0700 and the socket 0660 of
// the daemon's own user.
func startJobSocket(ctx context.Context, cfg *Config, iso *jobIsolation, cgroupRoot string, h http.Handler, log *slog.Logger) (*jobSocketServer, error) {
	path := cfg.EffectiveJobSocket()
	if err := checkJobSocketDir(path, cfg.Socket, iso != nil); err != nil {
		return nil, err
	}
	opt := api.ListenOptions{SocketMode: 0o660}
	var jobUID *uint32
	if iso != nil {
		uid, gid := iso.User.UID, iso.User.GID
		jobUID = &uid
		opt.DirMode, opt.DirGID = 0o750, &gid
		if filepath.Dir(filepath.Dir(path)) == filepath.Dir(cfg.Socket) {
			opt.ParentMode = 0o711 // /run/swapos: the job user walks through it, nothing else
		}
	}
	opt.Allow = api.JobRule(jobUID)
	ln, err := api.ListenWith(path, opt)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	ident := &api.Identifier{Log: log}
	if cgroupRoot != "" {
		mi, err := os.ReadFile("/proc/self/mountinfo")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			ln.Close()
			return nil, fmt.Errorf("read mountinfo: %w", err)
		}
		ident.CgroupRoot = cgroupRelPath(cgroupRoot, string(mi))
		log.Info("job socket identifies callers by cgroup", "cgroup_path", ident.CgroupRoot)
	} else {
		// Nobody can be identified: serve health and audit only.
		ident.Open = func(net.Conn, api.Peer) (api.PidFD, error) { return nil, errors.New("cgroups are disabled") }
		log.Warn("cgroups disabled: the job socket serves health and audit only")
	}
	// Every job can connect here: cap the connections, resolve callers off the
	// accept loop, and give the server timeouts.
	jl := api.NewJobListener(ln, ident, api.ConnLimits{}, log)
	s := &jobSocketServer{path: path, ln: jl, done: make(chan error, 1)}
	go func() { s.done <- api.ServeWith(ctx, jl, h, ident.ConnContext, api.JobServer) }()
	log.Info("serving job socket", "socket", path)
	return s, nil
}

// systemDirs are directories a job socket must not live in, and whose direct
// children it must not live in either (except /run/swapos itself): with
// job_user the daemon sets the mode and group of the socket's directory.
var systemDirs = []string{"/", "/run", "/tmp", "/var", "/var/run", "/etc", "/usr"}

// checkJobSocketDir refuses a job_socket whose directory is a well-known system
// directory or a direct child of one, or already exists holding anything but
// the socket itself (and the admin socket, when both share a directory). The
// directory of the admin socket is exempt from the first rule: the daemon has
// accepted it already.
func checkJobSocketDir(path, adminSocket string, jobUser bool) error {
	dir := filepath.Clean(filepath.Dir(path))
	admin := filepath.Dir(adminSocket)
	if jobUser && dir == filepath.Clean(admin) {
		// With a job user the daemon makes the socket's directory group-accessible
		// to the job gid: that must not be the admin socket's directory.
		return fmt.Errorf("job_socket %s: with job_user its directory must not be the admin socket's (%s)", path, dir)
	}
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("job_socket %s: its directory %s is a symlink", path, dir)
	}
	if dir != filepath.Clean(admin) {
		parent := filepath.Dir(dir)
		for _, s := range systemDirs {
			if dir == s || (parent == s && dir != "/run/swapos") {
				return fmt.Errorf("job_socket %s: its directory %s is a system directory or directly below one; "+
					"use a directory of its own such as /run/swapos/job", path, dir)
			}
		}
	}
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("job_socket %s: %w", path, err)
	}
	for _, e := range ents {
		name := e.Name()
		if name == filepath.Base(path) || api.IsPrivateSocketDir(name) || (dir == filepath.Clean(admin) && name == filepath.Base(adminSocket)) {
			continue
		}
		return fmt.Errorf("job_socket %s: directory %s already holds %q; the job socket needs a directory of its own", path, dir, name)
	}
	return nil
}

// remove deletes the socket file after the server has stopped.
func (s *jobSocketServer) remove(log *slog.Logger) {
	if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Warn("remove job socket", "error", err)
	}
}

// stripJobSocketEnv removes SWAPOS_SOCKET from a job spec's extra environment:
// the daemon sets it to the job socket and a spec may not point a job elsewhere.
func stripJobSocketEnv(env []string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); k != "SWAPOS_SOCKET" {
			out = append(out, kv)
		}
	}
	return out
}
