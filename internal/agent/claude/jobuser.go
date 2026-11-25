package claude

import (
	"fmt"
	"syscall"

	"github.com/swapos-dev/swapos/internal/supervisor"
)

// ExecHelperCommand is the hidden `swapos` subcommand that sets no_new_privs and
// then execs the agent (ADR-0014 §1). The runtime starts a job as
// `swapos __exec -- <agent argv>` when a job user is configured.
const ExecHelperCommand = "__exec"

// ErrNoCgroupFD means a job could not be started directly inside its cgroup while
// a job user is configured. There is no fallback: moving the pid after start
// leaves a window in which a fork escapes the cgroup (ADR-0014 §1).
//
// Like every refusal that retrying cannot fix, it wraps supervisor.ErrPermanent:
// the supervisor fails the job with the reason instead of retrying every tick.
var ErrNoCgroupFD = fmt.Errorf("%w: claude: job_user is set but the job cannot be started inside its cgroup "+
	"(needs cgroup v2 under cgroup_root and Linux 5.7+ CLONE_INTO_CGROUP); refusing to run it unconfined", supervisor.ErrPermanent)

// permanent marks err as a refusal the supervisor must not retry.
func permanent(err error) error { return fmt.Errorf("%w: %w", supervisor.ErrPermanent, err) }

// JobUser is the unprivileged identity agent processes run as (ADR-0014 §1).
type JobUser struct {
	Name string
	UID  uint32
	GID  uint32
}

// credential is the SysProcAttr credential: the user's uid and gid, no
// supplementary groups (an empty, non-nil slice makes Go call setgroups(0)).
func (u *JobUser) credential() *syscall.Credential {
	return &syscall.Credential{Uid: u.UID, Gid: u.GID, Groups: []uint32{}}
}
