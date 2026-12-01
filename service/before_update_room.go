package service

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// beforeUpdateRoom says whether a copy fits on the disk it is written to.
type beforeUpdateRoom struct {
	Fits bool
	// Need is the size of everything the copy would hold
	Need int64
	// Short names the filesystems that would be left with less than 10 % free
	Short []string
}

// checkBeforeUpdateRoom tells whether the entries can be copied while leaving at
// least 10 % of the disk free. Every entry is written under BeforeUpdateRoot, so the
// need is summed on that one filesystem. The app's existing copy (oldCopy bytes)
// is removed once the new one is complete, so it counts as free. An unreadable
// size is an error: the caller must treat it as no room.
func checkBeforeUpdateRoom(
	entries []BackupEntry,
	oldCopy int64,
	sizeOf func(path string) (int64, error),
	disk func(path string) (fsKey string, free, total int64, err error),
) (beforeUpdateRoom, error) {
	var need int64
	for _, e := range entries {
		n, err := sizeOf(e.Path)
		if err != nil {
			return beforeUpdateRoom{}, err
		}
		need += n
	}

	key, free, total, err := disk(BeforeUpdateRoot)
	if err != nil {
		return beforeUpdateRoom{}, err
	}

	room := beforeUpdateRoom{Fits: free+oldCopy-need >= total/10, Need: need}
	if !room.Fits {
		room.Short = []string{key}
	}

	return room, nil
}

// dirSize adds up the regular files under path without following symlinks. A
// path that does not exist counts 0.
var dirSize = func(path string) (int64, error) {
	var sum int64
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			sum += info.Size()
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}

	return sum, err
}

// diskOf reports the filesystem holding path (its device id), and its free and
// total bytes. A path that does not exist yet is measured at its nearest existing
// parent.
var diskOf = func(path string) (string, int64, int64, error) {
	for {
		if _, err := os.Lstat(path); err == nil || path == filepath.Dir(path) {
			break
		}
		path = filepath.Dir(path)
	}

	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return "", 0, 0, err
	}
	var fsStat unix.Statfs_t
	if err := unix.Statfs(path, &fsStat); err != nil {
		return "", 0, 0, err
	}

	bsize := int64(fsStat.Bsize)

	return strconv.FormatUint(uint64(st.Dev), 10), int64(fsStat.Bavail) * bsize, int64(fsStat.Blocks) * bsize, nil
}
