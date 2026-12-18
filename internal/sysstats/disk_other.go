//go:build !(linux || darwin || freebsd || dragonfly || windows)

package sysstats

import "github.com/shirou/gopsutil/v4/disk"

func diskFree(path string) (uint64, error) {
	u, err := disk.Usage(path)
	if err != nil {
		return 0, err
	}
	return u.Free, nil
}
