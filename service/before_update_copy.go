package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

const beforeUpdateManifestFile = "manifest.json"

// copyTree copies src onto dst keeping owners, modes and symlinks, sharing blocks when the
// filesystem can. A directory is copied as its contents into dst; a file as dst itself.
// A var so tests can make it fail.
var copyTree = func(ctx context.Context, src, dst string) error {
	// Stat, not Lstat: a symlink to a folder is copied through, its contents are the data
	info, err := os.Stat(src)
	if err != nil {
		return err
	}

	args := []string{"--reflink=auto", "-a", src, dst}
	if info.IsDir() {
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return err
		}
		args = []string{"--reflink=auto", "-a", src + "/.", dst + "/"}
	} else if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}

	if out, err := exec.CommandContext(ctx, "cp", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("cp %s: %w: %s", src, err, strings.TrimSpace(string(out)))
	}

	return nil
}

// takeBeforeUpdateCopy keeps the app's own data, its compose files and its .env as they are
// now, so a failed update can put them back. It is written beside the previous copy
// (<app>.new) and swapped in once complete, so a copy that fails leaves the previous one.
// dropOldFirst removes the previous copy (and the image tags that hold) before writing:
// there is room only without it.
func takeBeforeUpdateCopy(
	ctx context.Context, cli imageTagger, app *ComposeApp, covered, notCovered []BackupEntry,
	from, to string, images map[string]string, dropOldFirst bool,
) (m BeforeUpdateManifest, err error) {
	dir := beforeUpdateDir(app.Name)
	newDir, oldDir := dir+".new", dir+".old"

	if err := os.RemoveAll(newDir); err != nil {
		return m, err
	}
	if err := os.RemoveAll(oldDir); err != nil {
		return m, err
	}
	if dropOldFirst {
		if err := dropBeforeUpdateCopy(ctx, cli, app.Name); err != nil {
			return m, err
		}
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(newDir)
		}
	}()

	if err := os.MkdirAll(newDir, 0o700); err != nil {
		return m, err
	}

	m = BeforeUpdateManifest{App: app.Name, TakenAt: backupClock(), From: from, To: to, Images: images}
	m.Stamp = m.TakenAt.UTC().Format("20060102T150405.000Z")
	for i, e := range covered {
		if e.Path == "" {
			continue
		}
		rel := fmt.Sprintf("data/%d", i)
		var size int64
		// the folder a link points at is what is copied and measured
		real, statErr := filepath.EvalSymlinks(e.Path)
		switch {
		case statErr == nil:
			if err := copyTree(ctx, real, filepath.Join(newDir, rel)); err != nil {
				return m, err
			}
			if size, err = dirSize(real); err != nil {
				return m, err
			}
		case errors.Is(statErr, fs.ErrNotExist):
			// nothing there yet: putting back will leave an empty folder, as a folder is made
			if err := os.MkdirAll(filepath.Join(newDir, rel), 0o755); err != nil {
				return m, err
			}
		default:
			return m, statErr
		}
		m.Bytes += size
		m.Entries = append(m.Entries, BeforeUpdateEntry{Path: e.Path, Copy: rel})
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
	for _, f := range m.Files {
		if err := copyTree(ctx, f.Path, filepath.Join(newDir, f.Copy)); err != nil {
			return m, err
		}
	}

	// complete goes in last, by rename: a half-written manifest is never read as complete
	m.Complete = true
	text, err := json.Marshal(m)
	if err != nil {
		return m, err
	}
	tmp := filepath.Join(newDir, beforeUpdateManifestFile+".tmp")
	if err := os.WriteFile(tmp, text, 0o600); err != nil {
		return m, err
	}
	if err := os.Rename(tmp, filepath.Join(newDir, beforeUpdateManifestFile)); err != nil {
		return m, err
	}

	// swap
	_, statErr := os.Lstat(dir)
	hadOld := statErr == nil
	if hadOld {
		if err := os.Rename(dir, oldDir); err != nil {
			return m, err
		}
	}
	if err := os.Rename(newDir, dir); err != nil {
		if hadOld {
			err = errors.Join(err, os.Rename(oldDir, dir))
		}
		return m, err
	}
	_ = os.RemoveAll(oldDir)

	return m, nil
}

// readBeforeUpdateCopy gives the app's copy; nil, nil when there is none or it is not complete.
func readBeforeUpdateCopy(app string) (*BeforeUpdateManifest, error) {
	return readCopyAt(beforeUpdateDir(app), app)
}

// readCopyAt reads the copy kept in dir, which must be the app's own and complete.
func readCopyAt(dir, app string) (*BeforeUpdateManifest, error) {
	text, err := os.ReadFile(filepath.Join(dir, beforeUpdateManifestFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var m BeforeUpdateManifest
	if json.Unmarshal(text, &m) != nil || !m.Complete || m.App != app {
		return nil, nil
	}

	return &m, nil
}

// dockerVolumesRoot is where Docker keeps named volumes. A var so tests can change it.
var dockerVolumesRoot = "/var/lib/docker/volumes"

// checkBeforeUpdateManifest refuses a manifest that would make a put back write or empty
// something that is not the app's: a copy path that leaves the copy, an entry outside the
// app's data folder and the Docker volumes, a compose file given by a relative path.
func checkBeforeUpdateManifest(m BeforeUpdateManifest) error {
	if m.App == "" || m.App == "." || m.App == ".." || m.App != filepath.Base(m.App) {
		return fmt.Errorf("copy of an app with a name it cannot have: %q", m.App)
	}

	own := path.Join(filepath.ToSlash(appDataRoot), m.App)
	volumes := path.Clean(filepath.ToSlash(dockerVolumesRoot)) + "/"
	for _, e := range m.Entries {
		p := path.Clean(filepath.ToSlash(e.Path))
		if p != own && !strings.HasPrefix(p, own+"/") && !strings.HasPrefix(p, volumes) {
			return fmt.Errorf("copy names a path that is not %s's: %q", m.App, e.Path)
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
// go back where they were.
func putBeforeUpdateDataBack(ctx context.Context, m BeforeUpdateManifest) error {
	if err := checkBeforeUpdateManifest(m); err != nil {
		return err
	}
	dir := beforeUpdateDir(m.App)

	for _, e := range m.Entries {
		target := filepath.Clean(e.Path)
		src := filepath.Join(dir, e.Copy)

		info, err := os.Lstat(src)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if real, err := filepath.EvalSymlinks(target); err == nil {
				target = real
			} else if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			// a link that leads to "/" must never be emptied
			if !filepath.IsAbs(target) || filepath.Dir(target) == target {
				return fmt.Errorf("copy names a path it must not empty: %q", e.Path)
			}
			if old, err := os.Lstat(target); err == nil && !old.IsDir() {
				if err := os.Remove(target); err != nil {
					return err
				}
			}
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			if err := emptyDir(target); err != nil {
				return err
			}
		} else if err := os.RemoveAll(target); err != nil {
			return err
		}
		if err := copyTree(ctx, src, target); err != nil {
			return err
		}
	}

	for _, f := range m.Files {
		if err := copyTree(ctx, filepath.Join(dir, f.Copy), f.Path); err != nil {
			return err
		}
	}

	return nil
}

func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}

	return nil
}

// dropBeforeUpdateCopy removes the app's copy and the tags that hold its images.
func dropBeforeUpdateCopy(ctx context.Context, cli imageTagger, app string) error {
	m, _ := readBeforeUpdateCopy(app)
	err := os.RemoveAll(beforeUpdateDir(app))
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
// shortcut: the image tags of a gone app stay, the sweep has no daemon; release them where the app is removed.
func sweepBeforeUpdateCopies(installed []string) {
	entries, err := os.ReadDir(BeforeUpdateRoot)
	if err != nil {
		return
	}

	keep := map[string]bool{}
	for _, a := range installed {
		keep[a] = true

		dir := beforeUpdateDir(a)
		if _, err := os.Lstat(dir); err == nil {
			continue
		}
		for _, leftover := range []string{dir + ".new", dir + ".old"} {
			if m, _ := readCopyAt(leftover, a); m != nil && os.Rename(leftover, dir) == nil {
				break
			}
		}
	}

	for _, e := range entries {
		name := e.Name()
		stale := strings.HasSuffix(name, ".new") || strings.HasSuffix(name, ".old") || !keep[name]
		if !stale {
			if m, _ := readBeforeUpdateCopy(name); m == nil {
				stale = true
			}
		}
		if stale {
			if err := os.RemoveAll(filepath.Join(BeforeUpdateRoot, name)); err != nil {
				logger.Error("failed to remove a stale copy before update", zap.Error(err), zap.String("name", name))
			}
		}
	}
}
