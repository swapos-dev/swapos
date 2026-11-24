package creds

import "syscall"

const tmpfsMagic = 0x01021994

// onTmpfs reports whether path lives on a tmpfs.
func onTmpfs(path string) (bool, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return false, err
	}
	return uint32(st.Type) == tmpfsMagic, nil
}
