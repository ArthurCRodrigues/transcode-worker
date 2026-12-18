//go:build windows

package sysstats

import "golang.org/x/sys/windows"

// diskFree returns the bytes available to the calling user (honours quotas).
// x/sys is used directly rather than gopsutil/disk, whose package init writes
// to the registry when running as Administrator.
func diskFree(path string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var avail, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &avail, &total, &free); err != nil {
		return 0, err
	}
	return avail, nil
}
