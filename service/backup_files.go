package service

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/dockerlocation"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/restic"
)

// Backing up files and folders the owner chose, outside the apps (ReCasaOS/CasaOS#309): the
// settings of the machine somebody made by hand, /etc/fstab, a unit in /etc/systemd/system.
//
// Filed under a name of their own, beside the box's: the box comes back whole and as a mirror,
// and on a rebuilt or cloned machine a mirror of /etc/fstab may keep it from starting. These are
// put back one by one, by the owner, aside first.
//
// AppManagement runs as root: a path chosen here is copied to a destination outside the box.
// Each path is checked when it is saved, again before every backup, and again before anything
// is written back in place, against the same rules (checkFilesPath).

// FilesBackupName is the app name the chosen files and folders are filed under.
const FilesBackupName = "casaos-files"

// filesBackupTitle is what an alert calls a backup of them; the core shows it in place of the name.
const filesBackupTitle = `{"en_us":"System files"}`

// FilesBackupPathsPath keeps the list: one for the box, like the exclusions, and in the box's own
// backup (systemBackupPaths), so a restored box knows what it chose. The files themselves are not.
var FilesBackupPathsPath = "/var/lib/casaos/backups/extra-paths.json"

// filesBackupCap is the most a backup of them copies, all paths together, measured before the
// copy starts: a folder chosen by mistake must not turn into a copy of a whole disk.
const filesBackupCap int64 = 1 << 30

// filesBackupMaxPaths bounds the list.
const filesBackupMaxPaths = 100

var (
	ErrInvalidFilesPath = errors.New("this path cannot be backed up")
	ErrFilesTooBig      = errors.New("the files and folders chosen are too big to back up")
	ErrNoFilesChosen    = errors.New("no file or folder is chosen to back up")

	filesPathsLock sync.Mutex
)

// filesRefusedFixed are never backed up here, nor anything under them, nor a folder that holds
// one: the kernel's own trees, what is gone at the next start, the apps' and people's data, the
// box's own data folder (in the box's backup already), the containers' storage, and the
// accounts' password hashes. A variable so a test can put them in a folder of its own.
var filesRefusedFixed = []string{
	"/proc", "/sys", "/dev", "/run", "/tmp",
	"/DATA", constantsDataPath,
	"/var/lib/docker", "/var/lib/containerd", "/var/lib/containers",
	"/etc/shadow", "/etc/gshadow", "/etc/shadow-", "/etc/gshadow-",
}

// constantsDataPath is the data folder where it is by default, refused even when ApplyDataPath
// moved systemDataRoot: the old place may still hold the box's keys.
const constantsDataPath = "/var/lib/casaos"

// filesDockerLocation is where a move put Docker's data, "" for its default place. A seam for
// the tests.
var filesDockerLocation = func() string {
	return dockerlocation.New(path.Join(systemDataRoot, "docker-location.json")).State().Location
}

// filesRefusedRoots is every refused path, worked out now: the data folder, the box's fixed
// list and the place of Docker's data can change. Each also as the link it may be resolved to:
// /DATA kept on /mnt/disk1 refuses /mnt/disk1.
func filesRefusedRoots() []string {
	roots := slices.Clone(filesRefusedFixed)
	roots = append(roots, path.Clean(systemDataRoot))
	// the box's own files (rclone's configuration, Docker's logins, Tailscale's key...) are in
	// its own backup, and hold keys
	roots = append(roots, systemBackupPaths()...)
	if location := filesDockerLocation(); location != "" {
		roots = append(roots, path.Clean(location))
	}
	for _, root := range slices.Clone(roots) {
		if resolved, err := filepath.EvalSymlinks(root); err == nil && filepath.ToSlash(resolved) != root {
			roots = append(roots, filepath.ToSlash(resolved))
		}
	}

	return roots
}

// filesLstat is os.Lstat; a seam for the tests.
var filesLstat = os.Lstat

// cleanFilesPath is p as the list keeps it, or why it cannot be: a full path written the short
// way, nothing a person could misread.
func cleanFilesPath(p string) (string, error) {
	refuse := func(why string) error { return fmt.Errorf("%w: %q %s", ErrInvalidFilesPath, p, why) }
	switch {
	case p == "" || !strings.HasPrefix(p, "/"):
		return "", refuse("is not a full path, which starts with /")
	case len(p) > 4096 || strings.IndexFunc(p, unicode.IsControl) >= 0 || strings.Contains(p, "\\"):
		return "", refuse("is not a path this box can keep")
	case path.Clean(p) != p:
		return "", refuse("is not written the short way: " + path.Clean(p))
	case p == "/":
		return "", refuse("would be the whole system")
	}

	return p, nil
}

// checkFilesPath says why p, already clean, may not be backed up or written back to now, nil
// when it may. Refused: a refused path, what is under one or holds one; a path that is, or lies
// under, a symbolic link (a link is a door to somewhere else: the real path is to be chosen);
// what is not a file or a folder. A path that is not there is iofs.ErrNotExist.
func checkFilesPath(p string) error {
	refuse := func(why string) error { return fmt.Errorf("%w: %s %s", ErrInvalidFilesPath, p, why) }
	if root := refusedRoot(p); root != "" {
		return refuse("is or holds a part of the system that is never backed up here: " + root)
	}
	info, err := linkFree(p)
	if err != nil {
		return err
	}
	if info == nil {
		return fmt.Errorf("%w: %s is not on this box", iofs.ErrNotExist, p)
	}
	if !info.Mode().IsRegular() && !info.IsDir() {
		return refuse("is not a file or a folder")
	}

	// the same answer twice: what the system resolves p to is p
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil || filepath.ToSlash(resolved) != p {
		return refuse("does not resolve to itself")
	}

	return nil
}

// refusedRoot is the refused path p is, lies under or holds, "" when none.
func refusedRoot(p string) string {
	for _, root := range filesRefusedRoots() {
		if within(p, root) || within(root, p) {
			return root
		}
	}

	return ""
}

// linkFree reads every part of p from the top and refuses a symbolic link anywhere on the way,
// p itself included, or a part that cannot be read. It returns what p is, or nil when p alone is
// not there (its folder is): a missing folder on the way is refused too.
func linkFree(p string) (iofs.FileInfo, error) {
	refuse := func(why string) error { return fmt.Errorf("%w: %s %s", ErrInvalidFilesPath, p, why) }
	parts := strings.Split(strings.TrimPrefix(p, "/"), "/")
	var info iofs.FileInfo
	for i := range parts {
		q := "/" + strings.Join(parts[:i+1], "/")
		var err error
		info, err = filesLstat(q)
		if errors.Is(err, iofs.ErrNotExist) && i == len(parts)-1 {
			return nil, nil
		}
		if errors.Is(err, iofs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s is not on this box", iofs.ErrNotExist, p)
		}
		if err != nil {
			return nil, refuse("cannot be read: " + err.Error())
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, refuse("is or lies under a symbolic link, " + q + ": choose the folder it leads to")
		}
	}

	return info, nil
}

// FilesBackupPaths reads the list; a missing file is an empty one, one that cannot be read is an
// error, as for the exclusions. A file edited by hand is held to the same written rules.
func FilesBackupPaths() ([]string, error) {
	filesPathsLock.Lock()
	defer filesPathsLock.Unlock()

	content, err := os.ReadFile(FilesBackupPathsPath)
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	paths := []string{}
	if err := stdjson.Unmarshal(content, &paths); err != nil {
		return nil, fmt.Errorf("the files and folders to back up cannot be read; save the list again in Backups: %w", err)
	}
	for _, p := range paths {
		if _, err := cleanFilesPath(p); err != nil {
			return nil, err
		}
	}

	return paths, nil
}

// SetFilesBackupPaths replaces the list. Every path must be on this box now and pass
// checkFilesPath, none may hold another, and all of them together must fit under the cap.
func SetFilesBackupPaths(paths []string) error {
	if len(paths) > filesBackupMaxPaths {
		return fmt.Errorf("%w: at most %d paths", ErrInvalidFilesPath, filesBackupMaxPaths)
	}
	clean := []string{}
	for _, p := range paths {
		p, err := cleanFilesPath(strings.TrimSpace(p))
		if err != nil {
			return err
		}
		if !slices.Contains(clean, p) {
			clean = append(clean, p)
		}
	}
	sort.Strings(clean)
	for i, p := range clean {
		for _, q := range clean[i+1:] {
			if within(q, p) {
				return fmt.Errorf("%w: %s is inside %s, which is chosen already", ErrInvalidFilesPath, q, p)
			}
		}
	}
	for _, p := range clean {
		if err := checkFilesPath(p); err != nil {
			if errors.Is(err, iofs.ErrNotExist) {
				return fmt.Errorf("%w: %s is not on this box", ErrInvalidFilesPath, p)
			}

			return err
		}
	}
	// measured now as well: the owner hears it when choosing, not the night of the backup
	if _, err := planFilesBackup(clean); err != nil {
		return err
	}

	filesPathsLock.Lock()
	defer filesPathsLock.Unlock()
	encoded, err := stdjson.MarshalIndent(clean, "", "  ")
	if err != nil {
		return err
	}

	return writeFileSynced(FilesBackupPathsPath, encoded)
}

// writeFileSynced writes content to p through a temporary file synced before it takes the name:
// a power cut leaves the old file or the new one, never an empty one.
func writeFileSynced(p string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	temp, err := os.OpenFile(p+".tmp", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := temp.Write(content); err != nil {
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

	return os.Rename(temp.Name(), p)
}

// Why a part of a chosen folder is not copied.
const (
	filesLinkOut     = "a symbolic link to a part of the system that is never backed up here"
	filesLinkNowhere = "a symbolic link whose end cannot be told"
	filesLinkKept    = "a symbolic link: kept by a Restic destination, not by an rclone one"
	filesNotPlain    = "not a file or a folder"
	filesNotPresent  = "not present on this box"
)

// planFilesBackup is the entries of a backup of paths, checked and measured: each path passes
// checkFilesPath (one that is gone is skipped and said), the folders this box leaves out are
// left out (withoutExcluded), and inside a folder what is neither a file nor a folder, and a link
// that leads to a refused path, are left out too. Links are never followed. Every part is read
// before anything is copied: one that cannot be, or a folder that is a refused one under
// another name (a bind mount), refuses the backup, and so does a total over the cap.
func planFilesBackup(paths []string) ([]BackupEntry, error) {
	excluded, err := BackupExclusions()
	if err != nil {
		return nil, fmt.Errorf("could not tell which folders this box leaves out, so nothing was copied: %w", err)
	}

	entries := make([]BackupEntry, 0, len(paths))
	for _, p := range paths {
		entry := BackupEntry{Kind: BackupKindBind, Path: p, Target: p, Class: "config"}
		if err := checkFilesPath(p); errors.Is(err, iofs.ErrNotExist) {
			entry.Skip = filesNotPresent
		} else if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	entries = withoutExcluded(entries, excluded)

	refused := []os.FileInfo{}
	for _, root := range filesRefusedRoots() {
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			refused = append(refused, info)
		}
	}
	roots := filesRefusedRoots()
	// a refused file under another name: a hard link, a bind mount of /etc/shadow
	refusedFiles := []os.FileInfo{}
	for _, root := range roots {
		if info, err := os.Stat(root); err == nil && info.Mode().IsRegular() {
			refusedFiles = append(refusedFiles, info)
		}
	}

	var total int64
	var skipped []BackupEntry
	for i, entry := range entries {
		if entry.Skip != "" {
			continue
		}
		// what the box leaves out; what the walk leaves out itself it never goes into again
		configured := slices.Clone(entry.Exclude)
		err := filepath.WalkDir(entry.Path, func(p string, d iofs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel := filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(p, entry.Path), "/"))
			if rel != "" && slices.ContainsFunc(configured, func(x string) bool { return within(rel, x) }) {
				if d.IsDir() {
					return filepath.SkipDir
				}

				return nil
			}
			leaveOut := func(why string) {
				entries[i].Exclude = append(entries[i].Exclude, rel)
				skipped = append(skipped, BackupEntry{Kind: BackupKindBind, Path: filepath.ToSlash(p), Skip: why})
			}
			switch kind := d.Type(); {
			case kind&os.ModeSymlink != 0:
				// never followed by the copy; left out when it leads somewhere refused, or cannot be
				// told where it leads. /dev/null is a masked unit: it reads nothing.
				target, err := filepath.EvalSymlinks(p)
				target = filepath.ToSlash(target)
				switch {
				case err != nil:
					leaveOut(filesLinkNowhere)
				case target != "/dev/null" && slices.ContainsFunc(roots, func(r string) bool { return within(target, r) }):
					leaveOut(filesLinkOut)
				default:
					// said, not left out: restic keeps it, rclone's copy of a folder skips links
					skipped = append(skipped, BackupEntry{Kind: BackupKindBind, Path: filepath.ToSlash(p), Skip: filesLinkKept})
				}
			case kind.IsDir():
				info, err := d.Info()
				if err != nil {
					return err
				}
				for _, r := range refused {
					if os.SameFile(info, r) {
						return fmt.Errorf("%w: %s is a part of the system that is never backed up here, under another name", ErrInvalidFilesPath, filepath.ToSlash(p))
					}
				}
			case kind.IsRegular():
				info, err := d.Info()
				if err != nil {
					return err
				}
				for _, r := range refusedFiles {
					if os.SameFile(info, r) {
						return fmt.Errorf("%w: %s is a part of the system that is never backed up here, under another name", ErrInvalidFilesPath, filepath.ToSlash(p))
					}
				}
				if total += info.Size(); total > filesBackupCap {
					return fmt.Errorf("%w: over %d MiB together, the most a backup of them copies", ErrFilesTooBig, filesBackupCap>>20)
				}
			default:
				if rel == "" {
					return fmt.Errorf("%w: %s is not a file or a folder", ErrInvalidFilesPath, p)
				}
				leaveOut(filesNotPlain)
			}

			return nil
		})
		if err != nil {
			if errors.Is(err, ErrFilesTooBig) || errors.Is(err, ErrInvalidFilesPath) {
				return nil, err
			}

			return nil, fmt.Errorf("%w: %s could not be read whole, so nothing was copied: %v", ErrInvalidFilesPath, entry.Path, err)
		}
	}

	return append(entries, skipped...), nil
}

// FilesBackupOptions is one backup of the chosen files.
type FilesBackupOptions struct {
	Destination string
	Stamp       string
}

// filesEventContext is backupEventContext for the chosen files, with the title alerts show.
func filesEventContext(ctx context.Context, destination, stamp, kind string) context.Context {
	ctx = backupEventContext(ctx, &ComposeApp{Name: FilesBackupName}, destination, stamp, kind)
	properties := map[string]string{}
	for key, value := range common.PropertiesFromContext(ctx) {
		properties[key] = value
	}
	properties[common.PropertyTypeAppTitle.Name] = filesBackupTitle

	return common.WithProperties(ctx, properties)
}

// RunFilesBackup copies the chosen files and folders to a destination. Nothing is stopped for
// it: they are the machine's settings, not a database under a writer.
func RunFilesBackup(ctx context.Context, copier BackupCopier, opts FilesBackupOptions) (BackupManifest, error) {
	if opts.Destination == "" {
		return BackupManifest{}, errors.New("a backup needs a destination")
	}
	if opts.Stamp == "" {
		return BackupManifest{}, errors.New("a backup needs a name to file it under")
	}

	// everything checked and measured before anything is claimed or copied
	paths, err := FilesBackupPaths()
	if err != nil {
		return BackupManifest{}, err
	}
	if len(paths) == 0 {
		return BackupManifest{}, ErrNoFilesChosen
	}
	entries, err := planFilesBackup(paths)
	if err != nil {
		return BackupManifest{}, err
	}
	manifest := PlanBackup(FilesBackupName, entries, nil)
	// no chosen path is a link (checkFilesPath), so this asks of the path itself
	manifest.MarkBindFiles(isRegularFile)

	release, err := claimStamp(FilesBackupName, opts.Destination, opts.Stamp)
	if err != nil {
		return BackupManifest{}, err
	}
	defer release()
	defer markInProgress(FilesBackupName, "backup")()

	ctx = filesEventContext(ctx, opts.Destination, opts.Stamp, "backup")
	ctx, endLive := beginLive(ctx, FilesBackupName, opts.Destination, opts.Stamp)
	defer endLive()
	publishBackupBegin(ctx)

	tracked := newTrackedCopier(copier, opts.Destination, FilesBackupName, opts.Stamp)
	err = copyPlan(ctx, &manifest, tracked, opts.Destination, RootFor(FilesBackupName, opts.Stamp))
	err = stoppedFromInterface(ctx, err)
	if err != nil {
		publishBackupError(ctx, err)
		discardFailedRun(tracked)
		return manifest, err
	}
	publishBackupEnd(ctx)

	return manifest, nil
}

// FilesBackupOnDemand runs one backup of the chosen files and records it.
func FilesBackupOnDemand(ctx context.Context, copier BackupCopier, opts FilesBackupOptions) (BackupManifest, error) {
	record := BackupRunRecord{
		App: FilesBackupName, Destination: opts.Destination, Stamp: opts.Stamp,
		StartedAt: time.Now(), Scheduled: false,
	}

	manifest, err := RunFilesBackup(ctx, copier, opts)
	finishBackupRecord(&record, manifest, err)

	return manifest, err
}

// reservedBackupName is a name a destination files something under that is not an app: the
// box, the chosen files, the repository of restic. An app of that name is not backed up as one,
// a rebuild installs nothing of it, and a sync does not write there.
func reservedBackupName(name string) bool {
	// as it is filed, and whatever its case: " casaos-files " or casaos/files is the same folder
	name = backupFolderName(name)
	return strings.EqualFold(name, SystemBackupName) || strings.EqualFold(name, FilesBackupName) ||
		strings.EqualFold(name, restic.RepositoryFolder)
}

// ReservedBackupName is reservedBackupName for the routes.
func ReservedBackupName(name string) bool { return reservedBackupName(name) }

// ErrRestoreFilesWhole refuses a whole restore of the chosen files: they come back path by path.
var ErrRestoreFilesWhole = errors.New("the chosen files are restored path by path, never whole")
