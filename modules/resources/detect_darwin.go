//go:build darwin

package resources

import "golang.org/x/sys/unix"

func detectPlatformMemoryBytes() (int64, bool) {
	raw, err := unix.SysctlUint64("hw.memsize")
	if err != nil || raw == 0 || raw >= 1<<60 {
		return 0, false
	}
	return int64(raw), true
}
