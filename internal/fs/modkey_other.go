//go:build !darwin && !freebsd && !linux
// +build !darwin,!freebsd,!linux

package fs

import (
	"os"
	"time"
)

var zeroTime time.Time

func modKey(path string) (ModKey, error) {
	info, err := os.Stat(path)
	if err != nil {
		return ModKey{}, err
	}

	// We can't detect changes if the file system zeros out the modification time
	mtime := info.ModTime()
	if mtime == zeroTime || mtime.Unix() == 0 {
		return ModKey{}, modKeyUnusable
	}

	// Don't generate a modification key if the file is too new
	if mtime.Add(modKeySafetyGap * time.Second).After(time.Now()) {
		return ModKey{}, modKeyUnusable
	}

	result := ModKey{
		size:      info.Size(),
		mtime_sec: mtime.Unix(),
		mode:      uint32(info.Mode()),
	}

	// The "os.Stat" call above follows symbolic links, so its metadata
	// describes the link target. If this path is itself a symlink, also record
	// the link's own metadata from "os.Lstat". On these platforms the portable
	// ModKey has no target inode, so without this repointing a link at a
	// different target with the same size and modification time would produce
	// an identical key and stale cached contents.
	if linkInfo, err := os.Lstat(path); err == nil && linkInfo.Mode()&os.ModeSymlink != 0 {
		result.symlink = true
		result.symlinkMode = uint32(linkInfo.Mode())
		result.symlinkMtime = linkInfo.ModTime().Unix()
	}

	return result, nil
}
