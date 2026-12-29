package dockerlocation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// A drive added from the dashboard is mounted by ReCasaOS itself, after boot:
// a move onto it writes its line in /etc/fstab, so it is there before Docker
// starts. The comment above the line says which ones are ours.

const (
	fstabPath = "/etc/fstab"
	fstabMark = "# Written by CasaOS, Docker's data is on "
)

// fstabEntry is the line that mounts at boot what is mounted at mp now.
func (m *Mover) fstabEntry(ctx context.Context, mp string) (string, error) {
	out, err := m.Run(ctx, "findmnt", "-no", "UUID,FSTYPE,FSROOT", "--mountpoint", mp)
	if err != nil {
		return "", err
	}
	// the last line is the mount on top
	lines := strings.Split(strings.TrimSpace(out), "\n")
	f := strings.Fields(lines[len(lines)-1])
	if len(f) != 3 {
		return "", fmt.Errorf("the drive at %s has no UUID", mp)
	}
	uuid, fsType, fsRoot := f[0], f[1], f[2]

	options := "defaults,nofail"
	// always said on btrfs: the drive's default subvolume may not be its top
	if fsRoot != "/" || fsType == "btrfs" {
		// a part of a file system is a btrfs subvolume, or a bind mount that
		// a line by UUID would not reproduce
		if fsType != "btrfs" || strings.ContainsAny(fsRoot, ",\\") || (fsRoot != "/" && !m.isSubvolume(ctx, mp)) {
			return "", errors.New(mp + " shows only a part of its drive")
		}
		options += ",subvol=" + fsRoot
	}
	return fmt.Sprintf("UUID=%s %s %s %s 0 0", uuid, mp, fsType, options), nil
}

// isSubvolume says whether mp is the root of a btrfs subvolume, which always
// has inode 256: a plain folder bound there cannot be mounted by subvol=.
func (m *Mover) isSubvolume(ctx context.Context, mp string) bool {
	out, err := m.Run(ctx, "stat", "-c", "%i", mp)
	return err == nil && strings.TrimSpace(out) == "256"
}

// addFstabEntry appends line under a comment naming its drive.
func (m *Mover) addFstabEntry(line string) error {
	old, err := os.ReadFile(m.path(fstabPath))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	content := string(old)
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	f := strings.Fields(line)
	return m.writeFstab(content + fstabMark + f[0] + " " + f[1] + "\n" + line + "\n")
}

// dropFstabEntries takes our lines out, and nothing else. They stay while a
// mount unit does: without the drive's line, Docker would start at boot on an
// empty folder made on the system disk.
func (m *Mover) dropFstabEntries() error {
	for _, a := range areas {
		if exists(m.path(unitPath(a.unit))) {
			return nil
		}
	}
	b, err := os.ReadFile(m.path(fstabPath))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var kept []string
	source := "" // the drive the comment just read names
	found := false
	for _, l := range strings.Split(string(b), "\n") {
		if s, ok := strings.CutPrefix(l, fstabMark); ok {
			source, found = s, true
			continue
		}
		// only the line we wrote: ours may have been removed by hand
		if source == "" || !strings.HasPrefix(l, source+" ") {
			kept = append(kept, l)
		}
		source = ""
	}
	if !found {
		return nil
	}
	return m.writeFstab(strings.Join(kept, "\n"))
}

// writeFstab replaces the file in one step: a power cut leaves the old one or
// the new one, never half a file the machine would not boot from.
func (m *Mover) writeFstab(content string) error {
	// with the mode the file has: it may hold credentials
	mode := os.FileMode(0o644)
	if st, err := os.Stat(m.path(fstabPath)); err == nil {
		mode = st.Mode().Perm()
	}
	tmp := m.path(fstabPath + newSuffix)
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := writeSynced(tmp, []byte(content), mode); err != nil {
		return err
	}
	// the umask may have taken bits away
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return renameSynced(tmp, m.path(fstabPath))
}
