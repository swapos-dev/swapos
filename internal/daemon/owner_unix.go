//go:build unix

package daemon

import (
	"fmt"
	"os"
	"syscall"
)

// checkRootOwned requires path to be owned by uid and not writable by group or others.
func checkRootOwned(path string, uid uint32) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: cannot read the owner", path)
	}
	if st.Uid != uid {
		return fmt.Errorf("%s is owned by uid %d, want %d", path, st.Uid, uid)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by group or others (mode %04o)", path, fi.Mode().Perm())
	}
	return nil
}
