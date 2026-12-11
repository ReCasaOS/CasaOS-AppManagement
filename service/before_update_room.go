package service

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// beforeUpdateRoom says whether a copy fits on the disk it is written to.
type beforeUpdateRoom struct {
	Fits bool
	// Need is the size of everything the copy would hold
	Need int64
	// DropOldFirst is true when the copy only fits once the app's old copy is removed
	DropOldFirst bool
	// Disk is the mount point of the filesystem the copy is written to, Free its free bytes,
	// and Keep the bytes the copy must leave free on it
	Disk       string
	Free, Keep int64
}

// beforeUpdateKeepAtMost caps the room a copy must leave free: a tenth of a big disk is far
// more than its apps need to go on (ReCasaOS/CasaOS#307: a 51 MB copy refused with 36 GB free on 1 TB).
const beforeUpdateKeepAtMost = 5 << 30

// checkBeforeUpdateRoom tells whether the entries can be copied while leaving at
// least 10 % of the disk free, 5 GiB at most. Every entry is written under BeforeUpdateRoot, so the
// need is summed on that one filesystem. The app's existing copy (oldCopy bytes)
// is replaced only after the new one is complete, so it is dropped first only
// when the copy does not fit beside it (DropOldFirst). An unreadable
// size is an error, never a lack of room: the caller says it cannot be told.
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

	room := beforeUpdateRoom{Need: need, Disk: key, Free: free, Keep: min(total/10, beforeUpdateKeepAtMost)}
	switch {
	case free-need >= room.Keep:
		room.Fits = true
	case free+oldCopy-need >= room.Keep:
		room.Fits, room.DropOldFirst = true, true
	}

	return room, nil
}

// beforeStat is called before each file of a walk is measured; tests use it to
// make a file vanish mid-walk.
var beforeStat = func(string) {}

// dirSize adds up the regular files under path without following symlinks. A
// path that does not exist counts 0; a file that vanishes during the walk (a
// running app's temp file) is just left out.
var dirSize = func(ctx context.Context, path string) (int64, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}

	var sum int64
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, fs.ErrNotExist) && p != path {
			return nil
		}
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			beforeStat(p)
			info, err := d.Info()
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			sum += info.Size()
		}
		return nil
	})

	return sum, err
}

// diskOf reports the filesystem holding path (the mount point it hangs from), and its free and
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

	// the counts are in fragments: Frsize, when the filesystem gives it, else Bsize
	bsize := int64(fsStat.Bsize)
	if fsStat.Frsize != 0 {
		bsize = int64(fsStat.Frsize)
	}

	// climb to the mount point: the highest parent on the same device
	mount := path
	for parent := filepath.Dir(mount); parent != mount; parent = filepath.Dir(mount) {
		var ps unix.Stat_t
		if unix.Stat(parent, &ps) != nil || ps.Dev != st.Dev {
			break
		}
		mount = parent
	}

	return mount, int64(fsStat.Bavail) * bsize, int64(fsStat.Blocks) * bsize, nil
}
