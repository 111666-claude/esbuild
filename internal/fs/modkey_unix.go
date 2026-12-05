//go:build darwin || freebsd || linux
// +build darwin freebsd linux

package fs

import (
	"time"

	"golang.org/x/sys/unix"
)

func modKey(path string) (ModKey, error) {
	stat := unix.Stat_t{}
	if err := unix.Stat(path, &stat); err != nil {
		return ModKey{}, err
	}

	// We can't detect changes if the file system zeros out the modification time
	if stat.Mtim.Sec == 0 && stat.Mtim.Nsec == 0 {
		return ModKey{}, modKeyUnusable
	}

	// Don't generate a modification key if the file is too new
	now, err := unix.TimeToTimespec(time.Now())
	if err != nil {
		return ModKey{}, err
	}
	mtimeSec := stat.Mtim.Sec + modKeySafetyGap
	if mtimeSec > now.Sec || (mtimeSec == now.Sec && stat.Mtim.Nsec > now.Nsec) {
		return ModKey{}, modKeyUnusable
	}

	result := ModKey{
		inode:      stat.Ino,
		size:       stat.Size,
		mtime_sec:  int64(stat.Mtim.Sec),
		mtime_nsec: int64(stat.Mtim.Nsec),
		mode:       uint32(stat.Mode),
		uid:        stat.Uid,
	}

	// "stat" above follows symbolic links, so its metadata describes the link
	// target. If this path is itself a symlink, also record the link's own
	// metadata from "lstat". Repointing the link changes this metadata even if
	// the new target reports an identical "stat" result, which keeps cached file
	// contents from going stale when a symlink is swapped between two targets.
	linkStat := unix.Stat_t{}
	if err := unix.Lstat(path, &linkStat); err == nil && (linkStat.Mode&unix.S_IFMT) == unix.S_IFLNK {
		result.symlink = true
		result.symlinkInode = linkStat.Ino
		result.symlinkMode = uint32(linkStat.Mode)
		result.symlinkMtime = linkStat.Mtim.Sec
	}

	return result, nil
}
