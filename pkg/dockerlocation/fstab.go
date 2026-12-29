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
	fstabMark = "# Written by CasaOS: Docker's data is on this drive."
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
	if fsRoot != "/" {
		// a part of a file system is a btrfs subvolume, or a bind mount that
		// a line by UUID would not reproduce
		if fsType != "btrfs" || strings.ContainsAny(fsRoot, ",\\") {
			return "", errors.New(mp + " shows only a part of its drive")
		}
		options += ",subvol=" + fsRoot
	}
	return fmt.Sprintf("UUID=%s %s %s %s 0 0", uuid, mp, fsType, options), nil
}

// addFstabEntry appends line under the mark, and returns how to take it back.
func (m *Mover) addFstabEntry(line string) (func() error, error) {
	old, err := os.ReadFile(m.path(fstabPath))
	if err != nil {
		return nil, err
	}
	content := string(old)
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	if err := m.writeFstab(content + fstabMark + "\n" + line + "\n"); err != nil {
		return nil, err
	}
	return func() error { return m.writeFstab(string(old)) }, nil
}

// dropFstabEntries takes our lines out, and nothing else.
func (m *Mover) dropFstabEntries() error {
	b, err := os.ReadFile(m.path(fstabPath))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var kept []string
	ours := false
	found := false
	for _, l := range strings.Split(string(b), "\n") {
		switch {
		case l == fstabMark:
			ours, found = true, true
		case ours:
			ours = false
		default:
			kept = append(kept, l)
		}
	}
	if !found {
		return nil
	}
	return m.writeFstab(strings.Join(kept, "\n"))
}

// writeFstab replaces the file in one step: a power cut leaves the old one or
// the new one, never half a file the machine would not boot from.
func (m *Mover) writeFstab(content string) error {
	tmp := m.path(fstabPath + newSuffix)
	if err := writeSynced(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	return renameSynced(tmp, m.path(fstabPath))
}
