package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/restic"
)

// What a destination holds for a rebuild, said before anything is written: which apps,
// what they need, and which of their folders are on a disk this box does not have. The
// paths come from the manifests, so from outside: they are looked at, never written to.

// rebuildSource is what a check reads a destination with.
type rebuildSource interface {
	backupLister
	manifestFetcher
}

// RebuildCheckApp is one app of a destination, at its newest backup.
type RebuildCheckApp struct {
	Name  string `json:"name"`
	Stamp string `json:"stamp"`
	// Bytes is what the backup copied; 0 when it does not say.
	Bytes int64 `json:"bytes"`
	// Missing are its folders under /mnt or /media that no disk or share is mounted for.
	Missing    []string `json:"missing,omitempty"`
	Unreadable string   `json:"unreadable,omitempty"`
	Git        bool     `json:"git,omitempty"`
}

// RebuildCheck is what a rebuild from a destination would do.
type RebuildCheck struct {
	BoxStamps []string `json:"box_stamps"` // newest first
	// Apps, the oldest backup first: the order they are restored in, so that of two apps
	// holding one folder the newer backup is what stays.
	Apps         []RebuildCheckApp `json:"apps"`
	NeedBytes    int64             `json:"need_bytes"`
	FreeBytes    int64             `json:"free_bytes"`
	UnknownSizes int               `json:"unknown_sizes"`
	// NeedsPassword: the destination keeps a repository whose key this box does not hold.
	NeedsPassword bool `json:"needs_password,omitempty"`
	Shared       []string          `json:"shared,omitempty"`
}

// ErrNoBoxBackup is a destination a rebuild cannot start from.
var ErrNoBoxBackup = errors.New("this destination holds no backup of a box")

// ErrRepositoryLocked is a destination whose backups of the box, if any, are in a repository
// this box has no key for.
var ErrRepositoryLocked = errors.New("this destination keeps its backups in a repository: enter its password first")

// mountPoints is where something is mounted; a variable so a test says what is.
var mountPoints = func() ([]string, error) {
	content, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}

	return parseMountInfo(string(content)), nil
}

// freeBytes is the room left on the file system mounted at point.
var freeBytes = func(point string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(point, &stat); err != nil {
		return 0, err
	}

	return int64(stat.Bavail) * int64(stat.Bsize), nil
}

// parseMountInfo is the mount points of /proc/self/mountinfo: its fifth field, where a
// space and a few others are written as three octal digits.
func parseMountInfo(content string) []string {
	var points []string
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		point := fields[4]
		for i := 0; i+3 < len(point); i++ {
			if point[i] != '\\' {
				continue
			}
			if code, err := strconv.ParseUint(point[i+1:i+4], 8, 8); err == nil {
				point = point[:i] + string(rune(code)) + point[i+4:]
			}
		}
		points = append(points, point)
	}

	return points
}

// mountOf is the mount point p is on: the longest one holding it, "/" otherwise.
func mountOf(p string, mounts []string) string {
	on := "/"
	for _, point := range mounts {
		if len(point) > len(on) && within(p, point) {
			on = point
		}
	}

	return on
}

// absentPaths are the paths under /mnt or /media that would be written on the system disk:
// nothing is mounted for them. A network share sits two folders down, so the whole path is
// looked at and not its first folder.
func absentPaths(paths, mounts []string) []string {
	var absent []string
	for _, p := range paths {
		if (strings.HasPrefix(p, "/mnt/") || strings.HasPrefix(p, "/media/")) && mountOf(p, mounts) == "/" {
			absent = append(absent, p)
		}
	}

	return absent
}

// sourcePaths are where an app's backup was taken from, on the box that took it.
func sourcePaths(manifest BackupManifest) []string {
	var paths []string
	for _, operation := range manifest.Operations {
		if operation.Source != "" {
			paths = append(paths, operation.Source)
		}
	}

	return paths
}

// CheckRebuild reads what destination holds. It writes nothing.
func CheckRebuild(ctx context.Context, source rebuildSource, destination string) (RebuildCheck, error) {
	check := RebuildCheck{BoxStamps: []string{}, Apps: []RebuildCheckApp{}}

	held, err := DestinationContents(ctx, source, destination, nil)
	if err != nil {
		return check, err
	}
	mounts, err := mountPoints()
	if err != nil {
		return check, fmt.Errorf("the mounted disks cannot be read: %w", err)
	}

	used := map[string]bool{"/": true}
	folders := map[string][]string{} // app -> the folders its backup holds
	for _, entry := range held {
		if entry.App == restic.RepositoryFolder {
			// listed only when its key is not held: the engine leaves it out otherwise
			check.NeedsPassword = true
			continue
		}
		if entry.App == SystemBackupName {
			check.BoxStamps = entry.Stamps
			continue
		}
		app := RebuildCheckApp{Name: entry.App, Stamp: entry.Stamps[0]}
		manifest, err := fetchManifest(ctx, source, destination, RootFor(app.Name, app.Stamp))
		if err != nil {
			app.Unreadable = err.Error()
		} else {
			app.Bytes, app.Git = manifest.Bytes, manifest.Git != nil
			app.Missing = absentPaths(sourcePaths(manifest), mounts)
			if app.Bytes == 0 {
				check.UnknownSizes++
			}
			check.NeedBytes += app.Bytes
			for _, operation := range manifest.Operations {
				if operation.Source != "" {
					used[mountOf(operation.Source, mounts)] = true
				}
				if operation.Directory && operation.Kind == BackupKindBind {
					folders[app.Name] = append(folders[app.Name], operation.Source)
				}
			}
		}
		check.Apps = append(check.Apps, app)
	}
	if len(check.BoxStamps) == 0 {
		if check.NeedsPassword {
			return check, ErrRepositoryLocked
		}

		return check, ErrNoBoxBackup
	}

	sort.SliceStable(check.Apps, func(i, j int) bool {
		if check.Apps[i].Stamp != check.Apps[j].Stamp {
			return check.Apps[i].Stamp < check.Apps[j].Stamp
		}

		return check.Apps[i].Name < check.Apps[j].Name
	})
	for point := range used {
		free, err := freeBytes(point)
		if err != nil {
			return check, fmt.Errorf("the free space of %s cannot be read: %w", point, err)
		}
		check.FreeBytes += free
	}
	check.Shared = sharedFolders(folders)

	return check, nil
}

// sharedFolders are the folders one app holds that are, or are inside, another's.
func sharedFolders(folders map[string][]string) []string {
	var shared []string
	for app, mine := range folders {
		for other, theirs := range folders {
			if app == other {
				continue
			}
			for _, p := range mine {
				for _, q := range theirs {
					if within(p, q) {
						shared = append(shared, p)
					}
				}
			}
		}
	}
	slices.Sort(shared)

	return slices.Compact(shared)
}

// ValidateRebuild refuses what the destination does not hold: the names and the stamps of a
// request end up in paths at the destination.
func ValidateRebuild(ctx context.Context, lister backupLister, request RebuildRequest) error {
	held, err := DestinationContents(ctx, lister, request.Destination, nil)
	if err != nil {
		return err
	}
	stamps := map[string][]string{}
	for _, entry := range held {
		stamps[entry.App] = entry.Stamps
	}
	if !slices.Contains(stamps[SystemBackupName], request.BoxStamp) {
		return fmt.Errorf("the destination holds no backup of the box as of `%s`", request.BoxStamp)
	}
	seen := map[string]bool{}
	for _, app := range request.Apps {
		switch {
		case app.Name == SystemBackupName || app.Name == restic.RepositoryFolder || seen[app.Name]:
			return fmt.Errorf("`%s` is not an app to restore", app.Name)
		case !slices.Contains(stamps[app.Name], app.Stamp):
			return fmt.Errorf("the destination holds no backup of `%s` as of `%s`", app.Name, app.Stamp)
		}
		seen[app.Name] = true
	}

	return nil
}
