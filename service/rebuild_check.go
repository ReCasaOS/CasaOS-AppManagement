package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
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
	// Installed: this box runs it now, so a restore replaces what it holds.
	Installed bool `json:"installed,omitempty"`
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
	NeedsPassword bool     `json:"needs_password,omitempty"`
	Shared        []string `json:"shared,omitempty"`
	// Modules are the modules the newest readable backup of the box had installed; absent
	// when that could not be read.
	Modules []RebuildCheckModule `json:"modules,omitempty"`
	// VMs are the virtual machines the newest readable backup of the box holds the
	// definitions of; absent when it holds none or they could not be read.
	VMs []RebuildCheckVM `json:"vms,omitempty"`
}

// RebuildCheckVM is one virtual machine a box backup holds the definition of.
type RebuildCheckVM struct {
	Title string `json:"title"`
	// DisksFound is whether every disk of the VM is on this machine, where it was.
	DisksFound bool `json:"disks_found"`
}

// heldVMs reads the VMs a box backup names: its index alone, copied out of the backup into
// a folder of ours. nil when the backup holds no definitions or they cannot be read.
func heldVMs(ctx context.Context, source any, destination, root string, manifest BackupManifest) []RebuildCheckVM {
	// not the manifest's reader: with restic it reads a whole copy, never a file inside one
	browser, ok := source.(interface {
		CopyBack(ctx context.Context, destinationName, remotePath, sub, hostPath string) error
	})
	if !ok {
		return nil
	}
	at := slices.IndexFunc(manifest.Operations, func(o BackupOperation) bool { return o.Target == vmDefinitionsPath && o.Directory })
	if at < 0 {
		return nil
	}
	dir, err := os.MkdirTemp("", "casaos-check-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(dir)
	if err := browser.CopyBack(ctx, destination, path.Join(root, manifest.Operations[at].Destination), vmIndexName, filepath.Join(dir, vmIndexName)); err != nil {
		return nil
	}
	held, err := vmIndexIn(dir)
	if err != nil {
		return nil
	}
	var vms []RebuildCheckVM
	for _, vm := range held {
		found := !slices.ContainsFunc(vm.Disks, func(disk string) bool {
			_, err := os.Stat(disk)

			return err != nil
		})
		vms = append(vms, RebuildCheckVM{Title: vm.Title, DisksFound: found})
	}
	slices.SortFunc(vms, func(a, b RebuildCheckVM) int { return strings.Compare(a.Title, b.Title) })

	return vms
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

// sourcePaths are the folders of the old box an app's restore writes to or mounts: what
// the backup copied, and what it left out, which the installed app mounts all the same. A
// volume lives where this box's Docker keeps it, so it is not one of them.
func sourcePaths(manifest BackupManifest) []string {
	var paths []string
	for _, operation := range manifest.Operations {
		if operation.Source != "" && operation.Kind != BackupKindVolume {
			paths = append(paths, operation.Source)
		}
	}
	for _, skipped := range manifest.Skipped {
		if skipped.Path != "" && skipped.Kind != BackupKindVolume {
			paths = append(paths, skipped.Path)
		}
	}

	return paths
}

// how many runs of one app are tried, newest first, for one whose manifest reads
const runsTried = 3

// how many apps are read at once: one at a time, thirty apps outlast the dashboard's wait
const readsAtOnce = 8

// newestReadable is the newest of stamps whose manifest reads: it is written last, so a
// box that died during a backup leaves its newest run without one.
func newestReadable(ctx context.Context, source manifestFetcher, destination, app string, stamps []string) (int, BackupManifest, error) {
	var first error
	for i, stamp := range stamps {
		if i == runsTried {
			break
		}
		manifest, err := fetchManifest(ctx, source, destination, RootFor(app, stamp))
		if err == nil {
			return i, manifest, nil
		}
		if first == nil {
			first = err
		}
	}

	return 0, BackupManifest{}, first
}

// RebuildCheckModule is one module the backup of the box had installed: a rebuild installs it
// again, unless this machine already has it.
type RebuildCheckModule struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
}

// heldModules is the modules the backup of the box at root had installed, by one look at the
// names of its fiches. A destination that cannot be looked into, a backup without the
// configuration folder and a listing that fails all say nothing: the rebuild reads the
// names again when it restores the box.
func heldModules(ctx context.Context, source any, destination, root string, manifest BackupManifest) []RebuildCheckModule {
	browser, ok := source.(interface {
		List(ctx context.Context, destinationName, remotePath, sub string) ([]rclone.File, error)
	})
	if !ok {
		return nil
	}
	at := slices.IndexFunc(manifest.Operations, func(o BackupOperation) bool { return o.Target == etcCasaOS && o.Directory })
	if at < 0 {
		return nil
	}
	files, err := browser.List(ctx, destination, path.Join(root, manifest.Operations[at].Destination), "modules")
	if err != nil {
		return nil
	}
	var modules []RebuildCheckModule
	for _, file := range files {
		name, isFiche := strings.CutSuffix(file.Name, ".json")
		if isFiche && !file.Directory && moduleNameRe.MatchString(name) {
			modules = append(modules, RebuildCheckModule{Name: name, Installed: modulePresent(name)})
		}
	}
	slices.SortFunc(modules, func(a, b RebuildCheckModule) int { return strings.Compare(a.Name, b.Name) })

	return modules
}

// CheckRebuild reads what destination holds; installed is what this box runs. It writes
// nothing.
func CheckRebuild(ctx context.Context, source rebuildSource, destination string, installed map[string]bool) (RebuildCheck, error) {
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
			// from the newest one whose manifest reads on
			at, manifest, err := newestReadable(ctx, source, destination, entry.App, entry.Stamps)
			if err != nil {
				return check, fmt.Errorf("no recent backup of the box can be read: %w", err)
			}
			check.BoxStamps = entry.Stamps[at:]
			check.Modules = heldModules(ctx, source, destination, RootFor(entry.App, entry.Stamps[at]), manifest)
			check.VMs = heldVMs(ctx, source, destination, RootFor(entry.App, entry.Stamps[at]), manifest)
		}
	}

	var apps []BackupHeldApp
	for _, entry := range held {
		if entry.App != SystemBackupName && entry.App != restic.RepositoryFolder {
			apps = append(apps, entry)
		}
	}
	read := make([]struct {
		at       int
		manifest BackupManifest
		err      error
	}, len(apps))
	var wait sync.WaitGroup
	turns := make(chan struct{}, readsAtOnce)
	for i, entry := range apps {
		wait.Add(1)
		turns <- struct{}{}
		go func() {
			defer wait.Done()
			defer func() { <-turns }()
			read[i].at, read[i].manifest, read[i].err = newestReadable(ctx, source, destination, entry.App, entry.Stamps)
		}()
	}
	wait.Wait()

	for i, entry := range apps {
		app := RebuildCheckApp{Name: entry.App, Stamp: entry.Stamps[read[i].at], Installed: installed[entry.App]}
		if read[i].err != nil {
			app.Unreadable = read[i].err.Error()
		} else {
			manifest := read[i].manifest
			app.Bytes, app.Git = manifest.Bytes, manifest.Git != nil
			app.Missing = absentPaths(sourcePaths(manifest), mounts)
			if app.Bytes == 0 {
				check.UnknownSizes++
			}
			check.NeedBytes += app.Bytes
			for _, p := range sourcePaths(manifest) {
				used[mountOf(p, mounts)] = true
			}
			folders[app.Name] = boundFolders(manifest)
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

// boundFolders are the host folders an app's backup copied.
func boundFolders(manifest BackupManifest) []string {
	var folders []string
	for _, operation := range manifest.Operations {
		if operation.Directory && operation.Kind == BackupKindBind {
			folders = append(folders, path.Clean(operation.Source))
		}
	}

	return folders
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
	if !slices.Contains([]string{"", RebuildModeRebuild, RebuildModeClone}, request.Mode) {
		return errors.New("unknown mode")
	}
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
