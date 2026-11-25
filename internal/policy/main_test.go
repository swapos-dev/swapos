package policy

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain keeps the tests independent of the host's /etc/swapos and of the uid
// they run as: the marker file lives in a directory that does not exist.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "policy-marker")
	if err != nil {
		panic(err)
	}
	JobUIDsFile = filepath.Join(dir, "absent", "job-uids")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
