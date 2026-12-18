//go:build linux || darwin || freebsd || dragonfly

package sysstats

import "golang.org/x/sys/unix"

// diskFree returns the bytes available to unprivileged users (f_bavail), i.e.
// excluding the blocks reserved for root.
func diskFree(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
