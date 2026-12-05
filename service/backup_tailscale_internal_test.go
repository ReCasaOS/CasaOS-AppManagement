package service

import (
	"context"
	"errors"
	"os"
	"path"
	"runtime"
	"slices"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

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
	_, err := os.Stat(tailscaleStatePath + ".restored")
	assert.Assert(t, os.IsNotExist(err), "the temporary file never stays")
}

func TestRestoreBringsTailscaleBackOnAFreshMachine(t *testing.T) {
	restorer, units := tailscaleBox(t, "")

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	fileHolds(t, tailscaleStatePath, "backup")
	info, err := os.Stat(tailscaleStatePath)
	assert.NilError(t, err)
	assert.Equal(t, info.Mode().Perm(), os.FileMode(0o600))
	noTemporaryState(t)
	assert.Equal(t, len(report.Restored), 1)
	assert.DeepEqual(t, units.calls[:2], []string{"enable tailscaled", "start tailscaled"})
	assert.Assert(t, len(units.started) > 0 && len(report.Notes) == 0, "the box's units come after, no note: %v %v", units.started, report.Notes)
}

func TestRestoreLeavesARunningTailscale(t *testing.T) {
	restorer, units := tailscaleBox(t, "mine")
	units.active = true

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	fileHolds(t, tailscaleStatePath, "mine")
	noTemporaryState(t)
	assert.DeepEqual(t, report.Skipped, []BackupEntry{{Path: tailscaleStatePath, Skip: "Tailscale already runs on this machine: left as it is"}})
	assert.Equal(t, len(units.calls), 0)
}

func TestRestoreLeavesAnEnabledTailscale(t *testing.T) {
	restorer, units := tailscaleBox(t, "")
	units.enabled = true

	report, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	_, statErr := os.Stat(tailscaleStatePath)
	assert.Assert(t, os.IsNotExist(statErr))
	assert.Equal(t, report.Skipped[0].Skip, "Tailscale already runs on this machine: left as it is")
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
	restorer, units := tailscaleBox(t, "backup")

	_, err := restoreAsClone(restorer, units, false)
	assert.NilError(t, err)

	fileHolds(t, tailscaleStatePath, "backup")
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
	fileHolds(t, tailscaleStatePath, "backup")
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
	restorer, units := tailscaleBox(t, "")

	report, err := restoreAsClone(restorer, units, true)
	assert.NilError(t, err)

	_, statErr := os.Stat(tailscaleStatePath)
	assert.Assert(t, os.IsNotExist(statErr))
	assert.Equal(t, len(units.calls), 0)
	assert.Equal(t, len(report.Restored), 0)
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
