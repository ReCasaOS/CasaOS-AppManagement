package service

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ReCasaOS/CasaOS-Common/utils/constants"
	"golang.org/x/sys/unix"
)

// The core's widget histories may be on a configurable data path. This epoch
// lives on the fixed system path, so restoring the configuration of that path
// cannot make an earlier history eligible again. The entire stats folder is
// excluded from system backups.
var widgetHistoryRestoreEpoch = filepath.Join(constants.DefaultDataPath, "stats", "widget-history-restore-epoch")

// InitWidgetHistoryRestore announces support for invalidating widget history
// during restores. It preserves the epoch through ordinary restarts, updates
// and backups. Without a readable epoch the core cannot enable history.
func InitWidgetHistoryRestore() error {
	return writeWidgetHistoryEpoch(false)
}

// invalidateWidgetHistory changes the epoch before any system files are put
// back, including a restore of exactly the same files or a failed restore.
// The core compares it to its database's epoch before admitting any samples
// or queries. Never put this file back from a backup or remove it on success.
func invalidateWidgetHistory() error {
	return writeWidgetHistoryEpoch(true)
}

func writeWidgetHistoryEpoch(force bool) error {
	dir := filepath.Dir(widgetHistoryRestoreEpoch)
	// The parent is the box's own fixed data directory. Do not write through
	// links or directories writable by other users.
	parent, err := openDirNoLink(filepath.Dir(dir), 0o750)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	if err := checkEpochDir(parent); err != nil {
		return err
	}
	if err := unix.Mkdirat(parent, filepath.Base(dir), 0o750); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	fd, err := openFolderAt(parent, filepath.Base(dir))
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := checkEpochDir(fd); err != nil {
		return err
	}
	name := filepath.Base(widgetHistoryRestoreEpoch)
	var info unix.Stat_t
	err = unix.Fstatat(fd, name, &info, unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case err == nil:
		if info.Mode&unix.S_IFMT != unix.S_IFREG || info.Mode&0o077 != 0 || info.Uid != uint32(os.Geteuid()) {
			return fmt.Errorf("unsafe widget history epoch file")
		}
		if !force {
			return validateWidgetHistoryEpoch(fd, name)
		}
	case !errors.Is(err, unix.ENOENT):
		return err
	}

	var epoch [16]byte
	if _, err := rand.Read(epoch[:]); err != nil {
		return err
	}
	text := hex.EncodeToString(epoch[:])
	tmpName := ".widget-history-epoch-" + text
	tmpFD, err := unix.Openat(fd, tmpName, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_WRONLY|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(fd, tmpName, 0)
	tmp := os.NewFile(uintptr(tmpFD), tmpName)
	_, err = tmp.WriteString(text + "\n")
	if err == nil {
		err = tmp.Sync()
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := unix.Renameat(fd, tmpName, fd, name); err != nil {
		return err
	}
	// Commit the rename and (on a new installation) the creation of stats
	// before allowing a restore to change any of the files it protects.
	return errors.Join(unix.Fsync(fd), unix.Fsync(parent))
}

func checkEpochDir(fd int) error {
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return err
	}
	if info.Mode&0o022 != 0 || info.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("unsafe widget history epoch directory")
	}

	return nil
}

func validateWidgetHistoryEpoch(dir int, name string) error {
	fd, info, err := openRegularAt(dir, name)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	if info.Size != 33 || info.Mode&0o077 != 0 || info.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("invalid widget history epoch")
	}
	text, err := io.ReadAll(io.LimitReader(f, 34))
	if err != nil {
		return err
	}
	if len(text) != 33 || text[32] != '\n' {
		return fmt.Errorf("invalid widget history epoch")
	}
	raw, err := hex.DecodeString(string(text[:32]))
	if err != nil || hex.EncodeToString(raw) != string(text[:32]) {
		return fmt.Errorf("invalid widget history epoch")
	}
	return nil
}
