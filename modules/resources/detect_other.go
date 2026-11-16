//go:build !darwin && !freebsd && !openbsd && !netbsd

package resources

func detectPlatformMemoryBytes() (int64, bool) {
	return 0, false
}
