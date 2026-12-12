package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/moby/moby/client"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

const beforeUpdateManifestFile = "manifest.json"

// takeBeforeUpdateCopy keeps the app's own data, its compose files and its .env as they are
// now, so a failed update can put them back. It is written beside the previous copy
// (<app>.new) and swapped in once complete, so a copy that fails leaves the previous one.
// dropOldFirst removes the previous copy (and the image tags that hold) before writing:
// there is room only without it. firstComposeFrom, when set, is read in place of the first
// compose file: an update has already written its own there, and the copy keeps the one it replaced.
func takeBeforeUpdateCopy(
	ctx context.Context, cli imageTagger, app *ComposeApp, covered, notCovered []BackupEntry,
	from, to string, images map[string]string, dropOldFirst bool, firstComposeFrom string,
) (m BeforeUpdateManifest, err error) {
	name := app.Name
	newDir := beforeUpdateDir(name) + ".new"
	// the copies' folder is opened once: what is listed, renamed or removed in it is from that fd
	root, err := openDirNoLink(BeforeUpdateRoot, 0o700)
	if err != nil {
		return m, err
	}
	defer unix.Close(root)

	if err := removeAllAt(root, name+".new"); err != nil {
		return m, err
	}
	if err := removeAllAt(root, name+".old"); err != nil {
		return m, err
	}
	if dropOldFirst {
		if err := dropBeforeUpdateCopy(ctx, cli, name); err != nil {
			return m, err
		}
	}
	defer func() {
		if err != nil {
			_ = removeAllAt(root, name+".new")
		}
	}()

	if err := unix.Mkdirat(root, name+".new", 0o700); err != nil {
		return m, fmt.Errorf("%s: %w", newDir, err)
	}
	newFd, err := openFolderAt(root, name+".new")
	if err != nil {
		return m, err
	}
	defer unix.Close(newFd)

	m = BeforeUpdateManifest{App: app.Name, TakenAt: backupClock(), From: from, To: to, Images: images}
	m.Stamp = m.TakenAt.UTC().Format("20060102T150405.000Z")
	roots := &beforeUpdateRoots{app: app.Name}
	for i, e := range covered {
		if e.Path == "" {
			continue
		}
		rel := fmt.Sprintf("data/%d", i)
		var size int64
		if err := roots.check(ctx, e.Path); err != nil {
			return m, err
		}
		// the folder a link points at is what is copied and measured, if it is still the app's
		real, err := resolveAsFarAsItGoes(e.Path)
		if err != nil {
			return m, err
		}
		if err := roots.checkResolved(ctx, real); err != nil {
			return m, err
		}
		_, statErr := os.Stat(e.Path)
		switch {
		case statErr == nil:
			if err := copyTree(ctx, real, filepath.Join(newDir, rel)); err != nil {
				return m, err
			}
			if size, err = dirSize(ctx, real); err != nil {
				return m, err
			}
		case errors.Is(statErr, fs.ErrNotExist):
			// nothing there yet: putting back will leave an empty folder, as a folder is made
			made, err := openDirNoLink(filepath.Join(newDir, rel), 0o755)
			if err != nil {
				return m, err
			}
			unix.Close(made)
		default:
			return m, statErr
		}
		m.Bytes += size
		m.Entries = append(m.Entries, BeforeUpdateEntry{Path: e.Path, Copy: rel, Resolved: real})
	}
	for _, e := range notCovered {
		m.NotCovered = append(m.NotCovered, e.Path)
	}

	// compose files keep their order; each sits in its own numbered folder, two can share a basename
	for i, f := range app.ComposeFiles {
		m.Files = append(m.Files, BeforeUpdateEntry{Path: f, Copy: fmt.Sprintf("compose/%d/%s", i, filepath.Base(f))})
	}
	if _, err := os.Stat(app.EnvFile()); err == nil {
		m.Files = append(m.Files, BeforeUpdateEntry{Path: app.EnvFile(), Copy: "compose/.env"})
	}
	// the saved files are written, and summed, from the bytes read here: never read back
	saved := map[string][]byte{}
	for i, f := range m.Files {
		src := f.Path
		if i == 0 && firstComposeFrom != "" {
			src = firstComposeFrom
		}
		text, err := os.ReadFile(src)
		if err != nil {
			return m, err
		}
		if err := writeFileNoLink(newDir, f.Copy, text); err != nil {
			return m, err
		}
		saved[f.Copy] = text
	}

	// complete goes in last, by rename: a half-written manifest is never read as complete
	m.Complete = true
	text, err := json.Marshal(m)
	if err != nil {
		return m, err
	}
	if err := writeFileAt(newFd, beforeUpdateManifestFile+".tmp", text); err != nil {
		return m, err
	}
	if err := unix.Renameat(newFd, beforeUpdateManifestFile+".tmp", newFd, beforeUpdateManifestFile); err != nil {
		return m, err
	}
	saved[beforeUpdateManifestFile] = text
	// the checksums of the copy's own files, kept outside it; in place once the copy is
	commitSum, err := stageBeforeUpdateSum(m, saved)
	if err != nil {
		return m, err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(beforeUpdateSumPath(app.Name) + ".new")
		}
	}()

	// swap, under the lock the release of stale copy tags takes: it never reads the copies' folder
	// with this copy half swapped in, or the previous one half put back (CasaOS#310)
	beforeUpdateTagsMu.Lock()
	var st unix.Stat_t
	hadOld := unix.Fstatat(root, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil
	if hadOld {
		if err := unix.Renameat(root, name, root, name+".old"); err != nil {
			beforeUpdateTagsMu.Unlock()
			return m, err
		}
	}
	if err := unix.Renameat(root, name+".new", root, name); err != nil {
		if hadOld {
			err = errors.Join(err, unix.Renameat(root, name+".old", root, name))
		}
		beforeUpdateTagsMu.Unlock()
		return m, err
	}
	// a stop before this leaves the copy with checksums that are not its own: the sweep puts them in place
	if err := commitStagedSum(commitSum); err != nil {
		// without its checksums the copy is never used: the previous one is the app's again
		_ = removeAllAt(root, name)
		if hadOld {
			_ = unix.Renameat(root, name+".old", root, name)
		}
		beforeUpdateTagsMu.Unlock()
		return m, fmt.Errorf("%w: %w", errBeforeUpdateSumNotWritten, err)
	}
	beforeUpdateTagsMu.Unlock()
	_ = removeAllAt(root, name+".old")

	return m, nil
}

// commitStagedSum puts a copy's staged checksums in place. A variable so a test can fail it.
var commitStagedSum = func(commit func() error) error { return commit() }

// errBeforeUpdateSumNotWritten: the copy was made but its checksums could not be put in place.
var errBeforeUpdateSumNotWritten = errors.New("the copy's check file could not be written")

// readBeforeUpdateCopy gives the app's copy; nil, nil when there is none or it is not complete.
func readBeforeUpdateCopy(app string) (*BeforeUpdateManifest, error) {
	return readCopyAt(beforeUpdateDir(app), app)
}

// readCopyAt reads the copy kept in dir, which must be the app's own and complete.
func readCopyAt(dir, app string) (*BeforeUpdateManifest, error) {
	text, err := readFileNoLink(filepath.Join(dir, beforeUpdateManifestFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	return parseCopy(text, app), nil
}

// parseCopy is the manifest in text, nil unless it is app's and complete.
func parseCopy(text []byte, app string) *BeforeUpdateManifest {
	var m BeforeUpdateManifest
	if json.Unmarshal(text, &m) != nil || !m.Complete || m.App != app {
		return nil
	}

	return &m
}

// dockerVolumesRoot is where this box's Docker keeps named volumes: its root dir, which
// can be moved, plus "volumes". A var so tests can change it.
var dockerVolumesRoot = func(ctx context.Context) (string, error) {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return "", err
	}
	defer cli.Close()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	info, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return "", err
	}
	if info.Info.DockerRootDir == "" {
		return "", errors.New("the daemon does not say where it keeps its data")
	}

	return filepath.Join(info.Info.DockerRootDir, "volumes"), nil
}

// beforeUpdateRoots says which paths are an app's (see allow). Each root is kept as
// written and as its links resolve. The daemon is asked only when a path is not under
// the app's data folder.
type beforeUpdateRoots struct {
	app     string
	own     []string // appDataRoot/<app>
	data    []string // appDataRoot
	copies  []string // BeforeUpdateRoot
	links   []string // beforeUpdateLinkRoots
	volumes []string
	docker  []string // Docker's root dir, which holds the volumes root
	asked   bool
}

func bothForms(p string) []string {
	p = path.Clean(filepath.ToSlash(p))
	if real, err := filepath.EvalSymlinks(p); err == nil && filepath.ToSlash(real) != p {
		return []string{p, filepath.ToSlash(real)}
	}

	return []string{p}
}

func (r *beforeUpdateRoots) check(ctx context.Context, p string) error {
	return r.allow(ctx, p, false)
}

// checkResolved is check for where a link ended: it may also be a storage area.
func (r *beforeUpdateRoots) checkResolved(ctx context.Context, p string) error {
	return r.allow(ctx, p, true)
}

// allow accepts p only when it is the app's folder or under it, strictly under the
// volumes root, or (a link's target only) strictly under a storage area but outside the
// apps' folders and the copies. Never a root itself or a parent of one: emptying it
// would wipe every app, every volume or every user file.
func (r *beforeUpdateRoots) allow(ctx context.Context, p string, link bool) error {
	if r.data == nil {
		r.data = bothForms(appDataRoot)
		for _, d := range r.data {
			r.own = append(r.own, path.Join(d, r.app))
		}
		r.copies = bothForms(BeforeUpdateRoot)
		for _, l := range beforeUpdateLinkRoots {
			r.links = append(r.links, bothForms(l)...)
		}
	}

	p = path.Clean(filepath.ToSlash(p))
	refused := fmt.Errorf("copy names a path that is not %s's: %q", r.app, p)
	holds := func(roots []string) bool {
		for _, root := range roots {
			if p == "/" || under(root, []string{p}) {
				return true
			}
		}
		return false
	}
	if holds(r.data) || holds(r.copies) || holds(r.links) {
		return refused
	}
	if under(p, r.own) {
		return nil
	}
	if !r.asked {
		root, err := dockerVolumesRoot(ctx)
		if err != nil {
			return fmt.Errorf("cannot tell where Docker keeps its volumes: %w", err)
		}
		r.volumes = bothForms(root)
		for _, v := range r.volumes {
			r.docker = append(r.docker, path.Dir(v))
		}
		r.asked = true
	}
	// Docker's own store (images, containers) may sit on a storage root: only its volumes are an app's
	if holds(r.volumes) || under(p, r.docker) && !under(p, r.volumes) {
		return refused
	}
	if under(p, r.volumes) {
		return nil
	}
	// shortcut: another app's folder that is itself a link elsewhere is not known as that app's; refuse the installed apps' resolved folders too once the list is at hand here
	if link && under(p, r.links) && !under(p, r.data) && !under(p, r.copies) {
		return nil
	}

	return refused
}

func under(p string, roots []string) bool {
	for _, r := range roots {
		if p == r || strings.HasPrefix(p, r+"/") {
			return true
		}
	}

	return false
}

// checkBeforeUpdateManifest refuses a manifest that would make a put back write or empty
// something that is not the app's: a copy path that leaves the copy, an entry outside the
// app's data folder and the Docker volumes, a compose file given by a relative path.
func checkBeforeUpdateManifest(ctx context.Context, m BeforeUpdateManifest) error {
	if m.App == "" || m.App == "." || m.App == ".." || m.App != filepath.Base(m.App) {
		return fmt.Errorf("copy of an app with a name it cannot have: %q", m.App)
	}

	roots := &beforeUpdateRoots{app: m.App}
	for _, e := range m.Entries {
		if err := roots.check(ctx, e.Path); err != nil {
			return err
		}
		if !filepath.IsLocal(e.Copy) {
			return fmt.Errorf("copy names a place outside itself: %q", e.Copy)
		}
	}
	for _, f := range m.Files {
		if !filepath.IsAbs(f.Path) || !filepath.IsLocal(f.Copy) {
			return fmt.Errorf("copy names a file it cannot put back: %q from %q", f.Path, f.Copy)
		}
	}

	return nil
}

// putBeforeUpdateDataBack makes the covered folders what they were when the copy was
// taken: their contents are emptied, then the copy is written in, and the folder gets
// the owner and mode the copy saved. A folder that is a symlink stays one: what it points
// at is filled. Folders the copy does not hold are not touched. The compose files and .env
// go back where they were, only where the app a has them now. The copy's own files are checked
// against their checksums first.
func putBeforeUpdateDataBack(ctx context.Context, a *ComposeApp, m BeforeUpdateManifest) error {
	dir := beforeUpdateDir(m.App)
	if err := checkPutBackFiles(a, m); err != nil {
		return fmt.Errorf("%w: %w", errNothingPutBack, err)
	}
	// the saved files are read once and checked: those bytes are what is written
	saved := m.saved
	if saved == nil {
		var err error
		if saved, err = readCheckedCopyFiles(m); err != nil {
			return fmt.Errorf("%w: %w", errNothingPutBack, err)
		}
	}
	targets, err := beforeUpdateTargets(ctx, m)
	if err != nil {
		return fmt.Errorf("%w: %w", errNothingPutBack, err)
	}
	// each entry of the copy is reached without following a link before anything is emptied
	folder := make([]bool, len(m.Entries))
	for i, e := range m.Entries {
		st, err := statNoLink(filepath.Join(dir, e.Copy))
		if err != nil {
			return fmt.Errorf("%w: %w", errNothingPutBack, err)
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			folder[i] = true
		case unix.S_IFREG:
		default:
			return fmt.Errorf("%w: %s in the copy is neither a folder nor a file", errNothingPutBack, e.Copy)
		}
	}

	for i, e := range m.Entries {
		if err := putEntryBack(ctx, filepath.Join(dir, e.Copy), targets[i], folder[i]); err != nil {
			return err
		}
	}

	for _, f := range m.Files {
		if err := os.WriteFile(f.Path, saved[f.Copy], 0o600); err != nil {
			return err
		}
	}

	return nil
}

// errNothingPutBack: the put back refused before it wrote anything.
var errNothingPutBack = errors.New("nothing was put back")

// beforeUpdateTargets settles where each entry of the copy goes, before the first one is
// touched: a link swapped since the copy was taken (by a container that mounts a parent
// folder) must empty nothing.
func beforeUpdateTargets(ctx context.Context, m BeforeUpdateManifest) ([]string, error) {
	if err := checkBeforeUpdateManifest(ctx, m); err != nil {
		return nil, err
	}
	roots := &beforeUpdateRoots{app: m.App}
	targets := make([]string, len(m.Entries))
	for i, e := range m.Entries {
		// a link made, swapped or lost since (a disk not mounted), here or in a parent, empties and makes nothing
		real, err := resolveAsFarAsItGoes(e.Path)
		if err != nil {
			return nil, err
		}
		if real != e.Resolved {
			return nil, fmt.Errorf("%q now leads to %q, not %q: it is left alone", e.Path, real, e.Resolved)
		}
		if err := roots.checkResolved(ctx, real); err != nil {
			return nil, err
		}
		targets[i] = real
		// a link that leads to "/" must never be emptied
		if !filepath.IsAbs(targets[i]) || filepath.Dir(targets[i]) == targets[i] {
			return nil, fmt.Errorf("copy names a path it must not empty: %q", e.Path)
		}
	}

	return targets, nil
}

// putEntryBack makes target what src in the copy holds. The target is opened without following a
// link (its missing folders made) when its turn comes, then emptied and written through that fd.
func putEntryBack(ctx context.Context, src, target string, folder bool) error {
	parent, err := openDirNoLink(filepath.Dir(target), 0o755)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	name := filepath.Base(target)
	if !folder {
		if err := removeAllAt(parent, name); err != nil {
			return err
		}
		return copyTreeInto(ctx, src, target, parent, name)
	}

	var st unix.Stat_t
	err = unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case errors.Is(err, unix.ENOENT):
	case err != nil:
		return fmt.Errorf("%s: %w", target, err)
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return fmt.Errorf("%s is now a link: it is left alone", target)
	case st.Mode&unix.S_IFMT != unix.S_IFDIR:
		if err := unix.Unlinkat(parent, name, 0); err != nil {
			return fmt.Errorf("%s: %w", target, err)
		}
	}
	if err := unix.Mkdirat(parent, name, 0o755); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("%s: %w", target, err)
	}
	fd, err := openFolderAt(parent, name)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := emptyAt(fd); err != nil {
		return err
	}

	return copyTreeInto(ctx, src, target, fd, "")
}

// resolveAsFarAsItGoes is EvalSymlinks for a path that may not exist yet: its nearest
// existing parent resolved, the rest joined on.
func resolveAsFarAsItGoes(p string) (string, error) {
	p = filepath.Clean(p)
	real, err := filepath.EvalSymlinks(p)
	if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(p) == p {
		return real, err
	}
	parent, err := resolveAsFarAsItGoes(filepath.Dir(p))
	if err != nil {
		return "", err
	}

	return filepath.Join(parent, filepath.Base(p)), nil
}

// keptCopies is the stamp of the copy each app keeps whose name gives app's repository of
// held images: two names can share one (beforeUpdateRepo).
func keptCopies(app string) (stamps, images map[string]bool, err error) {
	root, err := openDirNoLink(BeforeUpdateRoot, 0)
	if err != nil {
		return nil, nil, err
	}
	defer unix.Close(root)
	names, err := folderNames(root)
	if err != nil {
		return nil, nil, err
	}

	stamps, images = map[string]bool{}, map[string]bool{}
	for _, name := range names {
		if beforeUpdateRepo(name) != beforeUpdateRepo(app) {
			continue
		}
		m, err := readBeforeUpdateCopy(name)
		if err != nil {
			return nil, nil, err
		}
		if m != nil {
			stamps[m.Stamp] = true
			for _, id := range m.Images {
				images[id] = true
			}
		}
	}

	return stamps, images, nil
}

// dropBeforeUpdateCopy removes the app's copy, its checksums and the tags that hold its images.
// A copies' folder that cannot be opened without following a link: nothing is removed or released.
func dropBeforeUpdateCopy(ctx context.Context, cli imageTagger, app string) error {
	root, err := openDirNoLink(BeforeUpdateRoot, 0)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	m, _ := readBeforeUpdateCopy(app)
	if err == nil {
		err = removeAllAt(root, app)
		unix.Close(root)
	} else {
		err = nil
	}
	if sumErr := os.Remove(beforeUpdateSumPath(app)); sumErr != nil && !errors.Is(sumErr, fs.ErrNotExist) {
		err = errors.Join(err, sumErr)
	}
	// the copy a put-back note would run again is gone: the note goes with it
	if n, _ := readInterruptedNote(app); err == nil && n != nil && n.Phase == notePhasePutBack {
		forgetInterruptedNote(app)
	}
	// a tag that stays only holds an image and the next release takes it: it does not fail the drop
	if cli != nil && m != nil {
		if relErr := releaseBeforeUpdateImages(ctx, cli, app, m.Stamp); relErr != nil {
			logger.Error("failed to release the image tags of a copy", zap.Error(relErr), zap.String("app", app))
		}
	}

	return err
}

// sweepBeforeUpdateCopies removes what a stopped update left (<app>.new, <app>.old), copies
// that never completed, and copies of apps that are no longer installed. A stop in the
// middle of the swap leaves no <app>, only complete leftovers: the newer one comes back first.
// The checksums of copies no longer there go too. listed is false when the copies' folder
// cannot be read (storage not mounted yet): then nothing is removed.
// shortcut: the image tags of a gone app stay, the sweep has no daemon; release them where the app is removed.
func sweepBeforeUpdateCopies(installed []string) (listed bool) {
	// one fd on the copies' folder, never through a link: what is listed, renamed and removed is there
	root, err := openDirNoLink(BeforeUpdateRoot, 0)
	if err != nil {
		logger.Info("the copies before an update cannot be listed: none is swept", zap.Error(err))
		return false
	}
	defer unix.Close(root)
	names, err := folderNames(root)
	if err != nil {
		logger.Info("the copies before an update cannot be listed: none is swept", zap.Error(err))
		return false
	}
	defer removeBeforeUpdateSums(root)

	keep := map[string]bool{}
	for _, a := range installed {
		keep[a] = true

		var st unix.Stat_t
		if unix.Fstatat(root, a, &st, unix.AT_SYMLINK_NOFOLLOW) != nil {
			for _, leftover := range []string{a + ".new", a + ".old"} {
				if m, _ := readCopyAt(filepath.Join(BeforeUpdateRoot, leftover), a); m != nil && unix.Renameat(root, leftover, root, a) == nil {
					break
				}
			}
		}
		promoteBeforeUpdateSum(a)
	}

	for _, name := range names {
		stale := strings.HasSuffix(name, ".new") || strings.HasSuffix(name, ".old") || !keep[name]
		if !stale {
			if m, _ := readBeforeUpdateCopy(name); m == nil {
				stale = true
			}
		}
		if stale {
			if err := removeAllAt(root, name); err != nil {
				logger.Error("failed to remove a stale copy before update", zap.Error(err), zap.String("name", name))
			}
		}
	}

	return true
}

// beforeUpdateLinkRoots are the storage areas a link inside the app's folder may lead to:
// a database folder on another disk. Anything else (/etc, /var/lib/casaos, /root, /) is refused.
var beforeUpdateLinkRoots = []string{"/DATA", "/mnt", "/media"}
