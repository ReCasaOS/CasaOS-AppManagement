package service

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/backupfilter"
)

// Folders the owner of the box never wants in a backup, whichever app mounts them: a
// share on a NAS an app only reads from, a media library that is kept somewhere else.
// One list for the box, because the same share is usually mounted by several apps, and
// forgetting it in one of them is a night spent copying it.

var (
	ErrInvalidBackupExclusion = errors.New("invalid backup exclusion")
	BackupExclusionsPath      = "/var/lib/casaos/backups/exclusions.json"

	backupExclusionsLock sync.Mutex
)

// The reason the manifest gives for a folder left out this way.
const backupExclusionSkip = "left out by this box's backup settings"

// BackupExclusions reads the list; a missing file is an empty one. A file that cannot be
// understood is an error, and whoever asked copies nothing: carrying on without the list
// would copy exactly what the owner asked to leave out. An empty file is one of those:
// SetBackupExclusions never writes one, a power cut does.
func BackupExclusions() ([]string, error) {
	backupExclusionsLock.Lock()
	defer backupExclusionsLock.Unlock()

	content, err := os.ReadFile(BackupExclusionsPath)
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}

	paths := []string{}
	if err := stdjson.Unmarshal(content, &paths); err != nil {
		return nil, fmt.Errorf("the folders left out of backups cannot be read; save the list again in Backups: %w", err)
	}

	// a file edited by hand is held to what PUT refuses
	return cleanBackupExclusions(paths)
}

// SetBackupExclusions replaces the list with what the owner chose.
func SetBackupExclusions(paths []string) error {
	clean, err := cleanBackupExclusions(paths)
	if err != nil {
		return err
	}

	backupExclusionsLock.Lock()
	defer backupExclusionsLock.Unlock()

	encoded, err := stdjson.MarshalIndent(clean, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(BackupExclusionsPath), 0o700); err != nil {
		return err
	}
	// synced before it takes the name: a power cut must leave the old list or the new one,
	// not an empty file
	temp, err := os.OpenFile(BackupExclusionsPath+".tmp", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := temp.Write(encoded); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}

	return os.Rename(temp.Name(), BackupExclusionsPath)
}

// cleanBackupExclusions is the list as it is kept: absolute host paths, written the short
// way, each once, sorted.
func cleanBackupExclusions(paths []string) ([]string, error) {
	clean := []string{}
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if !strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("%w: %q is not a full path, which starts with /", ErrInvalidBackupExclusion, p)
		}

		p = path.Clean(p)
		if p == "/" {
			return nil, fmt.Errorf("%w: leaving out / would leave out everything", ErrInvalidBackupExclusion)
		}
		if !slices.Contains(clean, p) {
			clean = append(clean, p)
		}
	}
	sort.Strings(clean)

	return clean, nil
}

// withoutExcluded marks as skipped the folders an app mounts from an excluded one or from
// inside one, and lists on a folder the excluded ones it holds (BackupEntry.Exclude): the
// copy and the restore leave those alone and take the rest. `/DATA/nas` excluded, a mount
// of `/DATA` is copied without it, and a restore neither deletes nor writes over it.
//
// shortcut: paths are compared as written, so a symlink to an excluded folder and a named
// volume kept on one are still copied; resolve both when somebody is bitten by it.
func withoutExcluded(entries []BackupEntry, excluded []string) []BackupEntry {
	for i, entry := range entries {
		if entry.Kind != BackupKindBind || entry.Skip != "" {
			continue
		}

		mount := path.Clean(entry.Path)
		inside := strings.TrimSuffix(mount, "/") + "/"
		entries[i].Exclude = nil
		for _, folder := range excluded {
			if mount == folder || strings.HasPrefix(mount, folder+"/") {
				entries[i].Skip = backupExclusionSkip
				entries[i].Exclude = nil
				break
			}
			if rel, found := strings.CutPrefix(folder, inside); found {
				entries[i].Exclude = append(entries[i].Exclude, rel)
			}
		}
	}

	return entries
}

// protectedInside is what a restore of a folder leaves alone: what this box leaves out
// inside it now, so an older backup that holds it writes nothing over it, and what the
// backup left out, so the restore deletes nothing the backup never held. The backup's
// list is read from a file on the destination: only plain paths under the folder count.
func protectedInside(here, held []string) []string {
	protected := slices.Clone(here)
	for _, rel := range held {
		plain := rel != "" && path.Clean(rel) == rel && !strings.HasPrefix(rel, "/") && rel != ".." && !strings.HasPrefix(rel, "../")
		if plain && rel != "." && !slices.Contains(protected, rel) {
			protected = append(protected, rel)
		}
	}
	sort.Strings(protected)

	return protected
}

// protectedUnder is the protected folders of a mount seen from `rest` under it: those
// inside it, relative to it, and whether `rest` is one of them or inside one.
func protectedUnder(protected []string, rest string) (under []string, inside bool) {
	if rest == "" {
		return protected, false
	}
	for _, folder := range protected {
		if rest == folder || strings.HasPrefix(rest, folder+"/") {
			return nil, true
		}
		if rel, found := strings.CutPrefix(folder, rest+"/"); found {
			under = append(under, rel)
		}
	}

	return under, false
}

// leavingAlone is ctx telling the engine to leave the protected folders alone, or an
// error when it cannot: its mirror would delete them, or write an older copy over them.
func leavingAlone(ctx context.Context, engine any, protected []string) (context.Context, error) {
	if len(protected) == 0 {
		return ctx, nil
	}
	if !backupfilter.Supported(engine) {
		return ctx, errors.New("this destination cannot leave alone the folders this box's backup settings leave out, so nothing was written there")
	}

	return backupfilter.With(ctx, protected), nil
}

// BackupInventoryHere is the app's inventory less what this box's settings leave out. A
// restore goes by the same list (see restoreBackup), so an excluded folder is neither
// copied nor written over by an older backup that still holds it.
func (a *ComposeApp) BackupInventoryHere() ([]BackupEntry, error) {
	excluded, err := BackupExclusions()
	if err != nil {
		return nil, err
	}

	return withoutExcluded(a.BackupInventory(), excluded), nil
}
