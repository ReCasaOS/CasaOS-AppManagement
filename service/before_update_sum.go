package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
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

// ErrCopyChanged refuses a copy whose own files are not the ones taken. The API answers 409.
var ErrCopyChanged = errors.New("the copy before the update was changed since it was taken")

// beforeUpdateSum is what "<app>.sum" holds: the copy's stamp and the SHA-256 of each of its
// own files, by their path in the copy.
type beforeUpdateSum struct {
	Stamp  string            `json:"stamp"`
	SHA256 map[string]string `json:"sha256"`
}

func beforeUpdateSumPath(app string) string { return filepath.Join(BeforeUpdateSumRoot, app+".sum") }

func sumOf(text []byte) string {
	sum := sha256.Sum256(text)
	return hex.EncodeToString(sum[:])
}

// stageBeforeUpdateSum writes the checksums of the copy's own files, given by their path in the
// copy as the take wrote them, beside the app's current ones; commit puts them in place, once the
// copy is. A copy that fails before keeps its own.
func stageBeforeUpdateSum(m BeforeUpdateManifest, files map[string][]byte) (commit func() error, err error) {
	s := beforeUpdateSum{Stamp: m.Stamp, SHA256: map[string]string{}}
	for _, name := range append([]string{beforeUpdateManifestFile}, copyFileNames(m)...) {
		text, ok := files[name]
		if !ok {
			return nil, fmt.Errorf("%s of the copy was not written", name)
		}
		s.SHA256[name] = sumOf(text)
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

// readBeforeUpdateSum is the checksums kept at p for the copy of stamp.
func readBeforeUpdateSum(p, stamp string) (beforeUpdateSum, error) {
	var s beforeUpdateSum
	text, err := os.ReadFile(p)
	if err != nil {
		return s, fmt.Errorf("%w: its checksums cannot be read: %w", ErrCopyChanged, err)
	}
	if err := json.Unmarshal(text, &s); err != nil || s.Stamp != stamp {
		return s, fmt.Errorf("%w: its checksums are not this copy's", ErrCopyChanged)
	}

	return s, nil
}

// checkBeforeUpdateSum refuses a copy whose own files are not the ones taken: files are their
// bytes as read, by their path in the copy; the manifest is checked when it is among them.
func checkBeforeUpdateSum(m BeforeUpdateManifest, files map[string][]byte) error {
	s, err := readBeforeUpdateSum(beforeUpdateSumPath(m.App), m.Stamp)
	if err != nil {
		return err
	}
	names := copyFileNames(m)
	if _, ok := files[beforeUpdateManifestFile]; ok {
		names = append(names, beforeUpdateManifestFile)
	}
	for _, name := range names {
		text, read := files[name]
		if want, ok := s.SHA256[name]; !ok || !read || sumOf(text) != want {
			return fmt.Errorf("%w: %s differs", ErrCopyChanged, name)
		}
	}

	return nil
}

// readCopyFiles reads each saved compose file and .env of the copy once, without following a link.
func readCopyFiles(m BeforeUpdateManifest) (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, name := range copyFileNames(m) {
		text, err := readFileNoLink(filepath.Join(beforeUpdateDir(m.App), name))
		if err != nil {
			return nil, fmt.Errorf("%w: %s cannot be read: %w", ErrCopyChanged, name, err)
		}
		files[name] = text
	}

	return files, nil
}

// readCheckedCopyFiles is readCopyFiles giving the bytes only when they are the ones taken.
func readCheckedCopyFiles(m BeforeUpdateManifest) (map[string][]byte, error) {
	files, err := readCopyFiles(m)
	if err != nil {
		return nil, err
	}

	return files, checkBeforeUpdateSum(m, files)
}

// readCheckedBeforeUpdateCopy is readBeforeUpdateCopy for a go-back: the manifest it returns is
// parsed from the bytes checked, and it carries the saved files as checked. nil, nil when there
// is no complete copy.
func readCheckedBeforeUpdateCopy(app string) (*BeforeUpdateManifest, error) {
	text, err := readFileNoLink(filepath.Join(beforeUpdateDir(app), beforeUpdateManifestFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCopyChanged, err)
	}
	m := parseCopy(text, app)
	if m == nil {
		return nil, nil
	}
	files, err := readCopyFiles(*m)
	if err != nil {
		return nil, err
	}
	files[beforeUpdateManifestFile] = text
	if err := checkBeforeUpdateSum(*m, files); err != nil {
		return nil, err
	}
	delete(files, beforeUpdateManifestFile)
	m.saved = files

	return m, nil
}

// promoteBeforeUpdateSum puts in place the checksums a take staged and did not put in place, when
// they are those of the app's copy now; staged ones of another copy go.
func promoteBeforeUpdateSum(app string) {
	staged := beforeUpdateSumPath(app) + ".new"
	if _, err := os.Stat(staged); err != nil {
		return
	}
	m, _ := readBeforeUpdateCopy(app)
	if m != nil {
		if _, err := readBeforeUpdateSum(staged, m.Stamp); err == nil {
			_ = os.Rename(staged, beforeUpdateSumPath(app))
			return
		}
	}
	_ = os.Remove(staged)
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

// removeBeforeUpdateSums removes the checksums of the apps that have no copy left in root, the
// copies' folder as the sweep opened it.
func removeBeforeUpdateSums(root int) {
	entries, err := os.ReadDir(BeforeUpdateSumRoot)
	if err != nil {
		return
	}
	for _, e := range entries {
		app, ok := strings.CutSuffix(e.Name(), ".sum")
		if !ok {
			app, ok = strings.CutSuffix(e.Name(), ".sum.new")
		}
		var st unix.Stat_t
		if err := unix.Fstatat(root, app, &st, unix.AT_SYMLINK_NOFOLLOW); ok && errors.Is(err, unix.ENOENT) {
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
