//go:build linux

package keepawake

func acquire(reason string) func() {
	// Without permission (polkit) systemd-inhibit just exits; that's fine.
	return holdWith("systemd-inhibit", "--what=sleep:idle", "--who=transcode-worker",
		"--why="+reason, "--mode=block", "sleep", "2147483647")
}
