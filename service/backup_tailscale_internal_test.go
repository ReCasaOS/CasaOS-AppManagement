package service

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

// what the fake destination holds for Tailscale's state
const backupState = `{"node":"backup"}`

// tailscaleStateAt moves the state file, with its place among the box's paths, to p: a test
// never writes where the host keeps it.
func tailscaleStateAt(t *testing.T, p string) {
	t.Helper()

	was, wasPaths, wasSecret := tailscaleStatePath, systemPaths, systemSecretFiles
	swap := func(list []string) []string {
		return slices.Replace(slices.Clone(list), slices.Index(list, was), slices.Index(list, was)+1, p)
	}
	tailscaleStatePath, systemPaths, systemSecretFiles = p, swap(systemPaths), swap(systemSecretFiles)
	t.Cleanup(func() { tailscaleStatePath, systemPaths, systemSecretFiles = was, wasPaths, wasSecret })
}

// tailscaleAnswers is what `tailscale status` says, and the waiting for it in milliseconds:
// a test runs no command.
func tailscaleAnswers(t *testing.T, state string, online bool) {
	t.Helper()

	wasOnline, wasWait, wasPoll := tailscaleOnline, tailscaleWait, tailscalePoll
	tailscaleOnline = func(context.Context) (string, bool) { return state, online }
	tailscaleWait, tailscalePoll = 20*time.Millisecond, time.Millisecond
	t.Cleanup(func() { tailscaleOnline, tailscaleWait, tailscalePoll = wasOnline, wasWait, wasPoll })
}

// tailscaleBox gives the box a Tailscale state of its own, or none, and a restorer for a backup of it.
func tailscaleBox(t *testing.T, own string) (*cloneRestorer, *fakeUnits) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("modes do not apply")
	}

	logInTempDir(t)
	tightenRestored = tightenModes
	if own != "" {
		assert.NilError(t, os.WriteFile(tailscaleStatePath, []byte(own), 0o600))
	}

	return cloneBackup(t, tailscaleStatePath), &fakeUnits{}
}

func noTemporaryState(t *testing.T) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(filepath.Dir(tailscaleStatePath), ".restored*"))
	assert.NilError(t, err)
	assert.Equal(t, len(left), 0, "the temporary file never stays: %v", left)
}

func TestRestoreBringsTailscaleBackOnAFreshMachine(t *testing.T) {
	restorer, units := tailscaleBox(t, "")

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	fileHolds(t, tailscaleStatePath, backupState)
	info, err := os.Stat(tailscaleStatePath)
	assert.NilError(t, err)
	assert.Equal(t, info.Mode().Perm(), os.FileMode(0o600))
	noTemporaryState(t)
	assert.Equal(t, len(report.Restored), 1)
	assert.DeepEqual(t, units.order, []string{"enable tailscaled", "start tailscaled", "start casaos-local-storage", "start casaos-user-service", "start casaos"})
	assert.Equal(t, len(report.Notes), 0)
}

func TestRestoreLeavesARunningTailscale(t *testing.T) {
	restorer, units := tailscaleBox(t, "mine")
	units.active = true

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	fileHolds(t, tailscaleStatePath, "mine")
	noTemporaryState(t)
	assert.DeepEqual(t, report.Skipped, []BackupEntry{{Path: tailscaleStatePath, Skip: "Tailscale already runs on this machine: left as it is"}})
	assert.DeepEqual(t, report.Notes, []string{"the place of this box on the relay's private network was not put back: Tailscale already runs on this machine: left as it is"})
	assert.Equal(t, len(units.calls), 0)
}

func TestRestoreLeavesAnEnabledTailscale(t *testing.T) {
	restorer, units := tailscaleBox(t, "")
	units.enabled = true

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	_, statErr := os.Stat(tailscaleStatePath)
	assert.Assert(t, os.IsNotExist(statErr))
	assert.Equal(t, report.Skipped[0].Skip, "Tailscale is set to start on this machine: left as it is")
	assert.DeepEqual(t, report.Notes, []string{"the place of this box on the relay's private network was not put back: Tailscale is set to start on this machine: left as it is"})
	assert.Equal(t, len(units.calls), 0)
}

func TestRestoreLeavesADifferentState(t *testing.T) {
	restorer, units := tailscaleBox(t, "mine")

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	fileHolds(t, tailscaleStatePath, "mine")
	noTemporaryState(t)
	assert.Equal(t, report.Skipped[0].Skip, "this machine has a Tailscale state of its own: left as it is")
	assert.Equal(t, len(report.Restored), 0)
	assert.Equal(t, len(units.calls), 0)
}

func TestRestoreAcceptsItsOwnEarlierState(t *testing.T) {
	restorer, units := tailscaleBox(t, backupState)

	_, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	fileHolds(t, tailscaleStatePath, backupState)
	noTemporaryState(t)
	assert.DeepEqual(t, units.calls[:2], []string{"enable tailscaled", "start tailscaled"})
}

func TestRestoreNotesANodeThatIsNotBack(t *testing.T) {
	restorer, units := tailscaleBox(t, "")
	tailscaleAnswers(t, "NeedsLogin", false)

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	assert.DeepEqual(t, report.Notes, []string{"the place of this box on the relay's private network came back, but the box is not on it: NeedsLogin"})
}

func TestRestoreNotesAUnitThatDoesNotStart(t *testing.T) {
	restorer, units := tailscaleBox(t, "")
	units.failStart = "tailscaled"

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	assert.DeepEqual(t, report.Notes, []string{"the place of this box on the relay's private network came back, but Tailscale did not start: systemd said no"})
	fileHolds(t, tailscaleStatePath, backupState)
}

// The state is in place and the box is this node: a later failure does not leave the unit down.
func TestRestoreStartsTailscaleWhenALaterCopyFails(t *testing.T) {
	_, units := tailscaleBox(t, "")
	manifest := cloneBackup(t, tailscaleStatePath, "/etc/casaos")
	manifest.failOn = path.Join(RootFor(SystemBackupName, restoreStamp), "binds/2")

	_, err := restoreAsClone(manifest, units, false)
	assert.Assert(t, err != nil)

	assert.DeepEqual(t, units.calls[:2], []string{"enable tailscaled", "start tailscaled"})
}

func TestCloneNeverStartsTailscale(t *testing.T) {
	keptBox(t) // a clone sets files aside: not in the host's folder
	restorer, units := tailscaleBox(t, "")

	report, err := restoreAsClone(restorer, units, true)
	assert.NilError(t, err)

	_, statErr := os.Stat(tailscaleStatePath)
	assert.Assert(t, os.IsNotExist(statErr))
	assert.Equal(t, len(units.calls), 0)
	assert.Equal(t, len(report.Restored), 0)
	assert.Equal(t, len(report.Notes), 0, "left out by design: nothing to say")
}

func TestTailscaleStateIsRootOnly(t *testing.T) {
	restorer, units := tailscaleBox(t, "")
	tightenRestored = func(string) error { return errors.New("no chmod here") }

	_, err := restoreAsClone(restorer, units, false)

	assert.Assert(t, err != nil, "a state that cannot be left to root only fails the restore")
	_, statErr := os.Stat(tailscaleStatePath)
	assert.Assert(t, os.IsNotExist(statErr), "and does not stay")
	noTemporaryState(t)
	assert.Equal(t, len(units.calls), 0)
}

func TestRestoreWithoutTailscaleStateIsUnchanged(t *testing.T) {
	_, units := tailscaleBox(t, "")
	restorer := cloneBackup(t, "/etc/casaos")

	_, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	assert.Equal(t, len(units.calls), 0)
	assert.Equal(t, len(units.activeAsked)+len(units.enabledAsked), 0)
}

// watchedFetch looks at the folder of the state, and runs a hook, when the backup's file is fetched.
type watchedFetch struct {
	*cloneRestorer
	folderMode os.FileMode
	folder     string
	during     func()
}

func (w *watchedFetch) RestoreFile(ctx context.Context, destination, remotePath, hostPath string) error {
	if info, err := os.Stat(filepath.Dir(hostPath)); err == nil {
		w.folderMode = info.Mode().Perm()
		w.folder = filepath.Base(filepath.Dir(hostPath))
	}
	if w.during != nil {
		w.during()
	}

	return w.cloneRestorer.RestoreFile(ctx, destination, remotePath, hostPath)
}

// the state in a folder of its own, absent or with the mode given
func tailscaleInFolder(t *testing.T, mode os.FileMode) (*watchedFetch, *fakeUnits) {
	t.Helper()

	_, units := tailscaleBox(t, "")
	folder := filepath.Join(t.TempDir(), "tailscale")
	tailscaleStateAt(t, filepath.Join(folder, "tailscaled.state"))
	if mode != 0 {
		assert.NilError(t, os.Mkdir(folder, 0o755))
		assert.NilError(t, os.Chmod(folder, mode))
	}

	return &watchedFetch{cloneRestorer: cloneBackup(t, tailscaleStatePath)}, units
}

// the folder is the owner's when it is there, and root only when it is made; the key is fetched
// into a folder of its own either way
func TestTheKeyIsFetchedIntoAFolderForRootOnly(t *testing.T) {
	for name, mode := range map[string]os.FileMode{"absent": 0, "open": 0o755} {
		restorer, units := tailscaleInFolder(t, mode)

		_, err := restoreAsClone(restorer, units, false)
		assert.NilError(t, err, name)

		assert.Equal(t, restorer.folderMode, os.FileMode(0o700), name)
		assert.Assert(t, strings.HasPrefix(restorer.folder, ".restored-"), name)
		want := os.FileMode(0o700)
		if mode != 0 {
			want = mode
		}
		info, err := os.Stat(filepath.Dir(tailscaleStatePath))
		assert.NilError(t, err)
		assert.Equal(t, info.Mode().Perm(), want, name)
		fileHolds(t, tailscaleStatePath, backupState)
		noTemporaryState(t)
	}
}

// a state that appears while the backup's is fetched is the machine's own
func TestAStateThatAppearsDuringTheFetchIsLeft(t *testing.T) {
	restorer, units := tailscaleBox(t, "")
	watched := &watchedFetch{cloneRestorer: restorer, during: func() {
		assert.NilError(t, os.WriteFile(tailscaleStatePath, []byte("theirs"), 0o600))
	}}

	report, err := restoreAsClone(watched, units, false)
	assert.NilError(t, err)

	fileHolds(t, tailscaleStatePath, "theirs")
	noTemporaryState(t)
	assert.Equal(t, report.Skipped[0].Skip, "this machine has a Tailscale state of its own: left as it is")
	assert.Equal(t, len(units.calls), 0)
}

// a Tailscale that started while the backup's state was fetched is not ours to replace
func TestATailscaleThatStartsDuringTheFetchIsLeft(t *testing.T) {
	restorer, units := tailscaleBox(t, "")
	watched := &watchedFetch{cloneRestorer: restorer, during: func() { units.active = true }}

	report, err := restoreAsClone(watched, units, false)
	assert.NilError(t, err)

	_, statErr := os.Stat(tailscaleStatePath)
	assert.Assert(t, os.IsNotExist(statErr))
	noTemporaryState(t)
	assert.Equal(t, report.Skipped[0].Skip, "Tailscale already runs on this machine: left as it is")
	assert.Equal(t, len(units.calls), 0)
}

// an earlier pass enabled the unit and it did not start: the next one tries again
func TestAnEnabledUnitOnTheStateOfAnEarlierPassIsStarted(t *testing.T) {
	restorer, units := tailscaleBox(t, backupState)
	units.enabled = true

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	fileHolds(t, tailscaleStatePath, backupState)
	noTemporaryState(t)
	assert.Equal(t, len(report.Skipped), 0)
	assert.DeepEqual(t, units.calls, []string{"enable tailscaled", "start tailscaled"})
}

func TestAnEnabledUnitOnAnotherStateIsLeft(t *testing.T) {
	restorer, units := tailscaleBox(t, "mine")
	units.enabled = true

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	fileHolds(t, tailscaleStatePath, "mine")
	noTemporaryState(t)
	assert.Equal(t, report.Skipped[0].Skip, "Tailscale is set to start on this machine: left as it is")
	assert.Equal(t, len(units.calls), 0)
}

// a machine with a running Tailscale is left alone before its files are read
func TestARunningTailscaleIsDecidedBeforeTheStateIsRead(t *testing.T) {
	restorer, units := tailscaleBox(t, "")
	units.active = true
	// a state that cannot be read
	assert.NilError(t, os.Mkdir(tailscaleStatePath, 0o700))

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	assert.Equal(t, report.Skipped[0].Skip, "Tailscale already runs on this machine: left as it is")
	assert.Equal(t, len(units.calls), 0)
}

// a status command that never answers does not keep the box's own services down for ever
func TestRestoreStopsWaitingForAStatusThatNeverAnswers(t *testing.T) {
	restorer, units := tailscaleBox(t, "")
	tailscaleOnline = func(ctx context.Context) (string, bool) {
		<-ctx.Done()

		return "no answer in time", false
	}

	started := time.Now()
	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	assert.Assert(t, time.Since(started) < 5*time.Second, "bound by the wait, not by the command")
	assert.DeepEqual(t, report.Notes, []string{"the place of this box on the relay's private network came back, but the box is not on it: no answer in time"})
}

// the relay no longer knows this node: waiting cannot help
func TestRestoreDoesNotWaitOnNeedsLogin(t *testing.T) {
	restorer, units := tailscaleBox(t, "")
	asked := 0
	tailscaleOnline = func(context.Context) (string, bool) { asked++; return "NeedsLogin", false }
	tailscaleWait, tailscalePoll = time.Minute, time.Minute

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	assert.Equal(t, asked, 1)
	assert.Equal(t, len(report.Notes), 1)
	assert.Assert(t, strings.HasSuffix(report.Notes[0], "NeedsLogin"))
}

// a state that is not JSON is not put in place, and Tailscale is not started on it
func TestRestoreLeavesAStateThatCannotBeRead(t *testing.T) {
	restorer, units := tailscaleBox(t, "")
	garbled := &garbledFetch{cloneRestorer: restorer}

	report, err := restoreAsClone(garbled, units, false)
	assert.NilError(t, err)

	_, statErr := os.Stat(tailscaleStatePath)
	assert.Assert(t, os.IsNotExist(statErr))
	noTemporaryState(t)
	assert.Equal(t, report.Skipped[0].Skip, "the backup's Tailscale state cannot be read: left out")
	assert.DeepEqual(t, report.Notes, []string{"the place of this box on the relay's private network was not put back: the backup's Tailscale state cannot be read: left out"})
	assert.Equal(t, len(units.calls), 0)
}

// garbledFetch brings back a state that is not JSON
type garbledFetch struct{ *cloneRestorer }

func (g *garbledFetch) RestoreFile(ctx context.Context, destination, remotePath, hostPath string) error {
	if err := g.cloneRestorer.RestoreFile(ctx, destination, remotePath, hostPath); err != nil {
		return err
	}

	return os.WriteFile(hostPath, []byte("not json"), 0o644)
}
