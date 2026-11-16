//go:build freebsd || openbsd || netbsd

package resources

import "golang.org/x/sys/unix"

func detectPlatformMemoryBytes() (int64, bool) {
	for _, key := range [...]string{"hw.physmem64", "hw.physmem"} {
		if raw, err := unix.SysctlUint64(key); err == nil && raw > 0 && raw < 1<<60 {
			return int64(raw), true
		}
		if raw32, err := unix.SysctlUint32(key); err == nil && raw32 > 0 {
			return int64(raw32), true
		}
	}
	return 0, false
}
