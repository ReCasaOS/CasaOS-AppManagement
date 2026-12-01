package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The copy's own files (its manifest, the compose files and the .env it saved) sit under /DATA,
// which apps can mount. Their checksums are kept outside it, and the copy's own files are
// checked against them before they are used.

// BeforeUpdateSumRoot holds one "<app>.sum" per copy, outside /DATA. A var so tests can move it.
var BeforeUpdateSumRoot = "/var/lib/casaos/before-update"

// beforeUpdateStorageRoot is the storage area that holds the apps' folders and the shared ones
// (Media, Downloads): a link from an app's folder into it, but out of the app's own, is not the
// app's. A var so tests can change it.
var beforeUpdateStorageRoot = "/DATA"

var errCopyChanged = errors.New("the copy before the update was changed since it was taken")

// beforeUpdateSum is what "<app>.sum" holds: the copy's stamp and the SHA-256 of each of its
// own files, by their path in the copy.
type beforeUpdateSum struct {
	Stamp  string            `json:"stamp"`
	SHA256 map[string]string `json:"sha256"`
}

func beforeUpdateSumPath(app string) string { return filepath.Join(BeforeUpdateSumRoot, app+".sum") }

// sumOfCopyFile is the SHA-256 of a file of the copy; a link is summed by where it points, as
// it is put back as a link.
func sumOfCopyFile(p string) (string, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := os.Readlink(p)
		if err != nil {
			return "", err
		}
		h.Write([]byte("link:" + target))
	case info.Mode().IsRegular():
		f, err := os.Open(p)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if _, err := io.Copy(h, f); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("%s is not a file", p)
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// stageBeforeUpdateSum writes the checksums of the copy in dir beside the app's current ones;
// commit puts them in place, once the copy is. A copy that fails before keeps its own.
func stageBeforeUpdateSum(dir string, m BeforeUpdateManifest) (commit func() error, err error) {
	s := beforeUpdateSum{Stamp: m.Stamp, SHA256: map[string]string{}}
	for _, name := range append([]string{beforeUpdateManifestFile}, copyFileNames(m)...) {
		if s.SHA256[name], err = sumOfCopyFile(filepath.Join(dir, name)); err != nil {
			return nil, err
		}
	}
	text, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(BeforeUpdateSumRoot, 0o700); err != nil {
		return nil, err
	}
	staged := beforeUpdateSumPath(m.App) + ".new"
	if err := os.WriteFile(staged, text, 0o600); err != nil {
		return nil, err
	}

	return func() error { return os.Rename(staged, beforeUpdateSumPath(m.App)) }, nil
}

func copyFileNames(m BeforeUpdateManifest) []string {
	names := []string{}
	for _, f := range m.Files {
		names = append(names, f.Copy)
	}

	return names
}

// checkBeforeUpdateSum refuses a copy whose own files are not the ones taken: manifest is the
// manifest's text as read (nil when the caller holds the manifest the take wrote).
func checkBeforeUpdateSum(m BeforeUpdateManifest, manifest []byte) error {
	text, err := os.ReadFile(beforeUpdateSumPath(m.App))
	if err != nil {
		return fmt.Errorf("%w: its checksums cannot be read: %w", errCopyChanged, err)
	}
	var s beforeUpdateSum
	if err := json.Unmarshal(text, &s); err != nil || s.Stamp != m.Stamp {
		return fmt.Errorf("%w: its checksums are not this copy's", errCopyChanged)
	}

	changed := func(name string) bool {
		want, ok := s.SHA256[name]
		if !ok {
			return true
		}
		if name == beforeUpdateManifestFile {
			got := sha256.Sum256(manifest)
			return hex.EncodeToString(got[:]) != want
		}
		got, err := sumOfCopyFile(filepath.Join(beforeUpdateDir(m.App), name))
		return err != nil || got != want
	}
	names := copyFileNames(m)
	if manifest != nil {
		names = append(names, beforeUpdateManifestFile)
	}
	for _, name := range names {
		if changed(name) {
			return fmt.Errorf("%w: %s differs", errCopyChanged, name)
		}
	}

	return nil
}

// readCheckedBeforeUpdateCopy is readBeforeUpdateCopy for a go-back: the manifest it returns
// and the files it names are the ones taken. nil, nil when there is no complete copy.
func readCheckedBeforeUpdateCopy(app string) (*BeforeUpdateManifest, error) {
	text, err := os.ReadFile(filepath.Join(beforeUpdateDir(app), beforeUpdateManifestFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m := parseCopy(text, app)
	if m == nil {
		return nil, nil
	}
	if err := checkBeforeUpdateSum(*m, text); err != nil {
		return nil, err
	}

	return m, nil
}

// checkPutBackFiles refuses a copy that would write a compose file or a .env the app does not
// have now.
func checkPutBackFiles(a *ComposeApp, m BeforeUpdateManifest) error {
	allowed := []string{filepath.Clean(a.EnvFile())}
	for _, f := range a.ComposeFiles {
		allowed = append(allowed, filepath.Clean(f))
	}
	for _, f := range m.Files {
		if !slices.Contains(allowed, filepath.Clean(f.Path)) {
			return fmt.Errorf("copy names a file that is not one of %s's compose files or its .env: %q", a.Name, f.Path)
		}
	}

	return nil
}

// removeBeforeUpdateSums removes the checksums of the apps that have no copy left.
func removeBeforeUpdateSums() {
	entries, err := os.ReadDir(BeforeUpdateSumRoot)
	if err != nil {
		return
	}
	for _, e := range entries {
		app, ok := strings.CutSuffix(e.Name(), ".sum")
		if !ok {
			app, ok = strings.CutSuffix(e.Name(), ".sum.new")
		}
		if _, err := os.Lstat(beforeUpdateDir(app)); ok && errors.Is(err, fs.ErrNotExist) {
			_ = os.Remove(filepath.Join(BeforeUpdateSumRoot, e.Name()))
		}
	}
}

// settleBeforeUpdateCovered moves out of the copy a folder of the app that is a link into the
// storage area but out of the app's own folder (a shared folder: neither copied nor put back),
// then drops a folder that lies inside another one the copy takes (copied with it).
func settleBeforeUpdateCovered(app string, covered, notCovered []BackupEntry) ([]BackupEntry, []BackupEntry) {
	own := bothForms(filepath.Join(appDataRoot, app))
	storage := bothForms(beforeUpdateStorageRoot)

	kept := []BackupEntry{}
	resolved := []string{}
	for _, e := range covered {
		real, err := resolveAsFarAsItGoes(e.Path)
		if err != nil {
			// the take tells why
			real = e.Path
		}
		real = filepath.ToSlash(filepath.Clean(real))
		if e.Kind != BackupKindVolume && under(real, storage) && !under(real, own) {
			notCovered = append(notCovered, e)
			continue
		}
		kept = append(kept, e)
		resolved = append(resolved, real)
	}

	once := []BackupEntry{}
	for i, e := range kept {
		inside := false
		for j, other := range resolved {
			if j != i && (resolved[i] == other && j < i || strings.HasPrefix(resolved[i], other+"/")) {
				inside = true
				break
			}
		}
		if !inside {
			once = append(once, e)
		}
	}

	return once, notCovered
}

// nightRolledBackKey carries, for the night's update of an app, the go-back it read for it.
type nightRolledBackKey struct{}

// withNightRolledBack is the night's update context: from is the image the owner went back
// from as the night read it, "" for none.
func withNightRolledBack(ctx context.Context, from string) context.Context {
	return context.WithValue(ctx, nightRolledBackKey{}, from)
}

// checkNightRolledBack refuses the night's update of an app its owner went back from after
// the night read it: it is held, and the next night judges it.
func checkNightRolledBack(ctx context.Context, app string) error {
	seen, ok := ctx.Value(nightRolledBackKey{}).(string)
	if !ok {
		return nil
	}
	autoUpdateLock.Lock()
	state, err := readAutoUpdate()
	autoUpdateLock.Unlock()
	if err != nil {
		return err
	}
	if state.RolledBackFrom[app] != seen {
		return ErrAppBusy{App: app, Running: "a go-back by its owner"}
	}

	return nil
}
