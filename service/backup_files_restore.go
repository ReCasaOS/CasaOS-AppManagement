package service

import (
	"context"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/restic"
)

// Putting chosen files back, path by path (ReCasaOS/CasaOS#309).
//
// Aside by default: into a folder of its own under the data folder, readable by root only,
// where nothing is written over and no container or share can read or change what came back
// (/DATA is mounted by both). The owner looks, then copies what they want themselves.
//
// In place only when asked, and only onto a path the box's list holds now: the manifest comes
// from a destination, so from outside, and does not choose where root writes. It picks the copy
// to read, nothing more. The copy goes over what is there and deletes nothing around it.

var (
	ErrRestoreFilesNeedPaths = errors.New("a restore of the chosen files names the paths to put back")
	ErrRestoreFilesInPlace   = errors.New("this path cannot be put back in place")
	ErrFilesRestoreRunning   = errors.New("a restore of the chosen files is running: wait for it to end")
)

// filesRestoredFolder is where the restores aside go, a child of the data folder: the box's own
// backup leaves it out (systemExclusions), and it is refused as a path to back up.
func filesRestoredFolder() string { return path.Join(systemDataRoot, "restored") }

// NewFilesAsideFolder makes the folder one restore aside writes into: new, under
// filesRestoredFolder, both readable by root only. A second restore never writes into the
// first's.
func NewFilesAsideFolder(stamp string) (string, error) {
	root := filesRestoredFolder()
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a folder: nothing is put aside there", root)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		return "", err
	}
	name := strings.NewReplacer("/", "-", "\\", "-", ":", "-", ".", "-").Replace(strings.TrimSpace(stamp))

	// made 0700 by MkdirTemp
	dir, err := os.MkdirTemp(root, name+"-")
	if err != nil {
		return "", err
	}

	return filepath.ToSlash(dir), nil
}

// EmptyFilesAside deletes what the restores aside put back. A link is removed, never followed.
// Not while a restore writes there: what it reports as put back would be gone.
func EmptyFilesAside() error {
	if !filesRestoreMu.TryLock() {
		return ErrFilesRestoreRunning
	}
	defer filesRestoreMu.Unlock()

	return os.RemoveAll(filesRestoredFolder())
}

// FilesRestoreOptions is one restore of chosen files.
type FilesRestoreOptions struct {
	Destination string
	Stamp       string
	// Paths in the backup, as browsing it names them
	Paths []string
	// Aside is the folder from NewFilesAsideFolder; "" puts the paths back in place
	Aside string
	// Held says the caller holds the restore lock (HoldFilesRestore) and releases it after
	Held bool
}

// filesRestoreMu makes restores of the chosen files run one after the other.
var filesRestoreMu sync.Mutex

// HoldFilesRestore takes the restore lock for a restore about to start, before its aside folder
// is made, so the folder cannot be emptied before the restore writes there; or says one runs.
func HoldFilesRestore() (release func(), err error) {
	if !filesRestoreMu.TryLock() {
		return nil, ErrFilesRestoreRunning
	}

	return filesRestoreMu.Unlock, nil
}

// RestoreFiles puts some paths of a backup of the chosen files back, aside or in place.
func RestoreFiles(ctx context.Context, restorer BackupPartialRestorer, opts FilesRestoreOptions) (RestoreReport, error) {
	report := RestoreReport{Restored: []BackupOperation{}, Missing: []BackupOperation{}, Skipped: []BackupEntry{}}
	switch {
	case opts.Destination == "":
		return report, ErrRestoreNeedsDestination
	case opts.Stamp == "":
		return report, ErrRestoreNeedsStamp
	case len(opts.Paths) == 0:
		return report, ErrRestoreFilesNeedPaths
	}
	if err := CheckRestorePaths(opts.Paths); err != nil {
		return report, err
	}

	if !opts.Held {
		filesRestoreMu.Lock()
		defer filesRestoreMu.Unlock()
	}
	defer markInProgress(FilesBackupName, "restore")()

	root := RootFor(FilesBackupName, opts.Stamp)
	manifest, err := fetchManifest(ctx, restorer, opts.Destination, root)
	if err != nil {
		return report, err
	}
	if manifest.App != FilesBackupName {
		return report, fmt.Errorf("the backup at %s is of `%s`, not of the chosen files", root, manifest.App)
	}
	// the list never nests, so a backup of it does not: one copy put back inside another
	// could make a link the next is written through
	held := dataOperations(manifest)
	for _, one := range held {
		for _, other := range held {
			if one.Destination != other.Destination && one.Target != "" && within(one.Target, other.Target) {
				return report, fmt.Errorf("%w: the backup names %s inside %s", ErrBackupPathOutside, one.Target, other.Target)
			}
		}
	}

	ctx = filesEventContext(ctx, opts.Destination, opts.Stamp, "restore")
	publishBackupBegin(ctx)
	err = restoreFiles(ctx, restorer, opts, manifest, root, &report)
	if err != nil {
		publishBackupError(ctx, err)
		return report, err
	}
	publishBackupEnd(ctx)

	return report, nil
}

func restoreFiles(ctx context.Context, restorer BackupPartialRestorer, opts FilesRestoreOptions, manifest BackupManifest, root string, report *RestoreReport) error {
	var listed []string
	var excluded []string
	if opts.Aside == "" {
		var err error
		if listed, err = FilesBackupPaths(); err != nil {
			return err
		}
		if excluded, err = BackupExclusions(); err != nil {
			return fmt.Errorf("could not tell which folders this box leaves out, so nothing was written: %w", err)
		}
	}

	// every path is checked before anything is written: a restore refused halfway through
	// would leave the box with half of it
	type planned struct {
		operation           BackupOperation
		rel, rest, hostPath string
		protected           []string
	}
	var plan []planned
	held := dataOperations(manifest)
	for _, wanted := range opts.Paths {
		rel, err := cleanBackupPath(wanted)
		if err != nil {
			return err
		}
		operation, rest, found := operationFor(held, rel)
		if !found {
			// the folder a single file is filed in (binds/1 for binds/1/fstab) stands for it
			operation, rest, found = fileFiledIn(held, rel)
		}
		if !found {
			return fmt.Errorf("%w: %q", ErrBackupPathNotHeld, wanted)
		}

		var hostPath string
		var protected []string
		if opts.Aside != "" {
			hostPath, err = asidePath(opts.Aside, operation, rest)
			if err != nil {
				return err
			}
		} else {
			// onto a path of the list as it is now, never one the manifest names
			if !slices.Contains(listed, operation.Target) {
				report.Missing = append(report.Missing, operation)
				continue
			}
			hostPath = operation.Target
			if rest != "" {
				hostPath = path.Join(hostPath, rest)
			}
			if err := checkInPlace(operation.Target, hostPath, heldFolderAt(ctx, restorer, opts.Destination, root, operation, rest)); err != nil {
				return err
			}
			entry := withoutExcluded([]BackupEntry{{Kind: BackupKindBind, Path: operation.Target}}, excluded)[0]
			if entry.Skip != "" {
				report.Missing = append(report.Missing, operation)
				continue
			}
			var inside bool
			protected, inside = protectedUnder(protectedInside(entry.Exclude, operation.Exclude), rest)
			if inside {
				report.Missing = append(report.Missing, operation)
				continue
			}
		}
		plan = append(plan, planned{operation: operation, rel: rel, rest: rest, hostPath: hostPath, protected: protected})
	}

	for i, one := range plan {
		operation, rel, rest, hostPath := one.operation, one.rel, one.rest, one.hostPath
		copyCtx, err := leavingAlone(ctx, restorer, one.protected)
		if err != nil {
			return fmt.Errorf("restoring %s: %w", rel, err)
		}
		publishBackupProgress(ctx, i, len(plan), rel)
		if opts.Aside != "" {
			// the folders above it, under the aside folder; the engine makes the rest
			if err := mkdirBelow(opts.Aside, path.Dir(hostPath)); err != nil {
				return fmt.Errorf("restoring %s: %w", rel, err)
			}
			// nor onto a link an earlier path of the same copy brought back
			if info, err := os.Lstat(hostPath); err == nil && info.Mode()&iofs.ModeSymlink != 0 {
				return fmt.Errorf("restoring %s: %w: %s is a link", rel, ErrBackupPathOutside, hostPath)
			}
			// nothing is there to keep the modes of, and the aside folder is root's alone
			copyCtx = restic.KeepingModes(copyCtx)
		} else if err := checkInPlace(operation.Target, hostPath, heldFolderAt(ctx, restorer, opts.Destination, root, operation, rest)); err != nil {
			// again, right before the copy: the first copies may have changed the box
			return err
		}
		err = restorer.CopyBack(copyCtx, opts.Destination, path.Join(root, operation.Destination), rest, hostPath)
		// see restorePaths: a folder that held no file is made
		if operation.Directory && operation.Empty && rest == "" && nothingThere(err) {
			err = makeRestoredFolder(hostPath)
		}
		if err != nil {
			return fmt.Errorf("restoring %s: %w", rel, err)
		}

		report.Restored = append(report.Restored, BackupOperation{
			Kind: operation.Kind, Source: hostPath, Destination: rel, Directory: operation.Directory && rest == "", Target: operation.Target,
		})
	}
	if opts.Aside != "" && len(report.Restored) > 0 {
		report.Notes = append(report.Notes, "put aside in "+opts.Aside+", readable by root only: nothing on the box was changed")
	}

	return nil
}

// fileFiledIn is the copy of one file filed right in folder rel, as MarkBindFiles files it.
func fileFiledIn(operations []BackupOperation, rel string) (BackupOperation, string, bool) {
	for _, operation := range operations {
		if !operation.Directory && path.Dir(operation.Destination) == rel {
			return operation, "", true
		}
	}

	return BackupOperation{}, "", false
}

// BackupTargets is, for each copy of a backup, the path on the box it was taken from, keyed by
// where the copy is filed and, for a file, by the folder it is filed in too: what a look inside
// a backup of the chosen files shows beside binds/1. Read from the manifest, so only shown.
func BackupTargets(ctx context.Context, browser BackupBrowser, destination, app, stamp string) (map[string]string, error) {
	manifest, err := fetchManifest(ctx, browser, destination, RootFor(app, stamp))
	if err != nil {
		return nil, err
	}
	targets := map[string]string{}
	for _, operation := range dataOperations(manifest) {
		if operation.Target == "" {
			continue
		}
		targets[operation.Destination] = operation.Target
		if !operation.Directory {
			targets[path.Dir(operation.Destination)] = operation.Target
		}
	}

	return targets, nil
}

// mkdirBelow makes dir, a folder under the aside folder, one folder at a time and never
// through a link: the aside folder must still be there, and each folder on the way must be one.
func mkdirBelow(aside, dir string) error {
	at := aside
	for _, name := range append([]string{""}, strings.Split(strings.TrimPrefix(strings.TrimPrefix(dir, aside), "/"), "/")...) {
		if name != "" {
			at = path.Join(at, name)
		}
		info, err := os.Lstat(at)
		if errors.Is(err, iofs.ErrNotExist) && at != aside {
			if err := os.Mkdir(at, 0o700); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&iofs.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s is not a folder of the aside folder", ErrBackupPathOutside, at)
		}
	}

	return nil
}

// asidePath is where a copy goes aside: its original path, under the aside folder. The original
// comes from the manifest, so it is held to a full clean path, and what is made of it must stay
// in the aside folder.
func asidePath(aside string, operation BackupOperation, rest string) (string, error) {
	original := operation.Target
	if _, err := cleanFilesPath(original); err != nil {
		return "", fmt.Errorf("the backup names a place that is not one: %w", err)
	}
	hostPath := path.Join(aside, original, rest)
	if !strings.HasPrefix(hostPath, aside+"/") {
		return "", fmt.Errorf("%w: %q", ErrBackupPathOutside, rest)
	}

	return hostPath, nil
}

// checkInPlace says why hostPath, the chosen path listed or a path under it, may not be written
// in place now. The chosen path is held to the rules of a backup (checkFilesPath), or, when it
// is gone, its folder is; nothing on the way to hostPath may be a link. Only a file goes over
// what is there, and only over a file: a folder goes back only where there is none, since an
// engine puts a file of the backup over a folder of the box, or a folder over a file, and what
// was there is lost. heldFolder says what the backup holds at hostPath, asked only then.
func checkInPlace(listed, hostPath string, heldFolder func() (bool, error)) error {
	refuse := func(why string) error { return fmt.Errorf("%w: %s %s", ErrRestoreFilesInPlace, hostPath, why) }
	if err := checkFilesPath(listed); err != nil && !errors.Is(err, iofs.ErrNotExist) {
		return fmt.Errorf("%w: %v", ErrRestoreFilesInPlace, err)
	}
	if root := refusedRoot(hostPath); root != "" {
		return refuse("is a part of the system that is never written here: " + root)
	}
	info, err := linkFree(hostPath)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRestoreFilesInPlace, err)
	}
	if info == nil {
		return nil
	}
	if info.IsDir() {
		return refuse("is a folder: a folder goes back in place only where there is none now. Put it aside, or choose the files in it")
	}
	if !info.Mode().IsRegular() {
		return refuse("is not a file or a folder")
	}
	folder, err := heldFolder()
	if err != nil {
		return refuse("cannot be told apart from a folder in the backup: " + err.Error())
	}
	if folder {
		return refuse("is a file where the backup holds a folder: a file and a folder are not put back over each other")
	}

	return nil
}

// heldFolderAt says whether the backup holds a folder at rest inside the copy of operation:
// the copy itself is what the manifest says, a path inside it is looked up in its folder.
func heldFolderAt(ctx context.Context, restorer BackupPartialRestorer, destination, root string, operation BackupOperation, rest string) func() (bool, error) {
	return func() (bool, error) {
		if rest == "" {
			return operation.Directory, nil
		}
		browser, ok := restorer.(BackupBrowser)
		if !ok {
			return false, errors.New("this destination cannot be looked into")
		}
		parent := path.Dir(rest)
		if parent == "." {
			parent = ""
		}
		files, err := browser.List(ctx, destination, path.Join(root, operation.Destination), parent)
		if err != nil {
			return false, err
		}
		for _, file := range files {
			if file.Name == path.Base(rest) {
				return file.Directory, nil
			}
		}

		return false, fmt.Errorf("%w: %q", ErrBackupPathNotHeld, rest)
	}
}

// FilesRestoreOnDemand runs one restore of chosen files and records it.
func FilesRestoreOnDemand(ctx context.Context, restorer BackupPartialRestorer, opts FilesRestoreOptions) (RestoreReport, error) {
	record := BackupRunRecord{
		App: FilesBackupName, Destination: opts.Destination, Stamp: opts.Stamp,
		StartedAt: time.Now(), Scheduled: false, Restore: true,
	}

	report, err := RestoreFiles(ctx, restorer, opts)

	record.FinishedAt = time.Now()
	record.Copied = len(report.Restored)
	record.SkippedCount = len(report.Missing)
	if err != nil {
		record.Error = err.Error()
	}
	if logErr := RecordBackupRun(record); logErr != nil {
		logger.Error("a restore ran and could not be written down", zap.Error(logErr), zap.String("app", FilesBackupName))
	}

	return report, err
}
