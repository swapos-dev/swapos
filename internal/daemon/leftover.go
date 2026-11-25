package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/swapos-dev/swapos/internal/account/creds"
	"github.com/swapos-dev/swapos/internal/cgroup"
)

// cfgJobUID is the job user's uid, or -1 when jobs share the daemon's uid.
func cfgJobUID(cfg *Config) int {
	u, err := cfg.ResolveJobUser()
	if err != nil || u == nil {
		return -1
	}
	return int(u.UID)
}

// jobCgroupsPopulated reports whether any job cgroup below the cgroup root still
// has a process in it. An unreadable one counts as populated (unknown is not
// empty). With cgroups disabled it returns known=false: nothing can be said.
func jobCgroupsPopulated(cfg *Config) (populated, known bool, err error) {
	root := cfg.ResolveCgroupRoot()
	if root == "" {
		return false, false, nil
	}
	ents, err := os.ReadDir(root)
	if err != nil {
		return true, true, err
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		p, perr := (&cgroup.Group{Path: filepath.Join(root, e.Name())}).Populated()
		if perr != nil || p {
			return true, true, perr
		}
	}
	return false, true, nil
}

// sweepLeftoverRunCopies gives back every account run copy that exists at
// daemon start. No job of this daemon holds one (leases live in memory), so a
// copy found now is a leftover from an earlier daemon (crash, kill, a release
// that failed): it may still belong to the job user, which the new daemon's
// Prepare would refuse as insecure, and it holds live tokens.
//
// Each goes through Acquire and release: they accept the job uid as owner while
// held, sync a refreshed token back to the credential source (a lost refresh
// token revokes the login, ADR-0013) and delete the copy, which is materialized
// afresh on next use. Nothing is touched while any job cgroup still has a
// process: that job is restarted by Reconcile and its tree killed first. A copy
// that cannot be adopted (it was tampered with) is kept and reported at error
// level; the materializer counts it for the insecure alert.
func sweepLeftoverRunCopies(ctx context.Context, mat *creds.Materializer, cfg *Config, jobUID int,
	populated func(*Config) (populated, known bool, err error), log *slog.Logger) {
	ents, err := os.ReadDir(cfg.AccountsRunDir)
	if err != nil {
		return // no run dir: nothing left over
	}
	var names []string
	for _, e := range ents {
		if e.IsDir() && creds.ValidAccount(e.Name()) == nil {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		return
	}
	pop, known, perr := populated(cfg)
	switch {
	case perr != nil || pop:
		log.Warn("leftover account run copies kept: a job cgroup still has processes (or could not be read)",
			"accounts", names, "error", perr)
		return
	case !known && jobUID < 0:
		log.Debug("leftover account run copies not swept: cgroups are off and jobs share the daemon uid")
		return
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		sctx, cancel := context.WithTimeout(ctx, prepareTimeout)
		_, release, err := mat.Acquire(sctx, name, jobUID)
		cancel()
		if err != nil {
			log.Error("ALERT: leftover account run copy could not be adopted and was kept", "account", name, "error", err)
			continue
		}
		if err := release(); err != nil {
			log.Error("ALERT: leftover account run copy was synced but could not be removed and was kept", "account", name, "error", err)
			continue
		}
		log.Info("removed a leftover account run copy from an earlier daemon (credentials synced back)", "account", name)
	}
}
