//go:build linux

package filecache

import (
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func DropAfterWrite(file *os.File) error {
	if !Enabled() {
		return nil
	}
	fd := int(file.Fd())
	defer runtime.KeepAlive(file)
	const flags = unix.SYNC_FILE_RANGE_WRITE | unix.SYNC_FILE_RANGE_WAIT_BEFORE | unix.SYNC_FILE_RANGE_WAIT_AFTER
	if err := unix.SyncFileRange(fd, 0, 0, flags); err != nil {
		if err := unix.Fdatasync(fd); err != nil {
			return err
		}
	}
	return unix.Fadvise(fd, 0, 0, unix.FADV_DONTNEED)
}

func DropAfterRead(file *os.File) {
	if !Enabled() {
		return
	}
	fd := int(file.Fd())
	_ = unix.Fadvise(fd, 0, 0, unix.FADV_DONTNEED)
	runtime.KeepAlive(file)
}
