package service

import (
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// holdAside leaves a kept list on the box, as a clone cut short does.
func holdAside(t *testing.T) {
	t.Helper()
	file := filepath.Join(keptBox(t), "db")
	writeTo(t, file, "mine")
	require.NoError(t, keepAside([]string{file}))
}

func TestBackupOfTheBoxIsRefusedWhileKeptFilesAreAside(t *testing.T) {
	logInTempDir(t)
	holdAside(t)
	units, copier := &fakeUnits{}, &fakeCopier{}

	_, err := RunSystemBackup(t.Context(), copier, units, SystemBackupOptions{Destination: "offsite", Stamp: restoreStamp, HoldStill: true})

	assert.ErrorIs(t, err, ErrKeptPending)
	assert.Empty(t, units.stopped)
	assert.Empty(t, copier.calls)
}

func TestBackupOfTheBoxRunsWithoutAKeptList(t *testing.T) {
	logInTempDir(t)
	keptBox(t)

	_, err := RunSystemBackup(t.Context(), &fakeCopier{}, &fakeUnits{}, SystemBackupOptions{Destination: "offsite", Stamp: restoreStamp})

	assert.NoError(t, err)
}

func TestPlainRestoreOfTheBoxIsRefusedWhileKeptFilesAreAside(t *testing.T) {
	data, _ := cloneBox(t)
	holdAside(t)
	restorer := cloneBackup(t, path.Join(data, "conf.json"))
	units := &fakeUnits{}

	_, err := restoreAsClone(restorer, units, false)

	assert.ErrorIs(t, err, ErrKeptPending)
	assert.Empty(t, units.stopped)
	assert.Empty(t, restorer.restored)
}

func TestCloseIsRefusedWhileKeptFilesAreAside(t *testing.T) {
	lister, destinations := closingBox(t)
	holdAside(t)

	_, err := CloseRebuild(lister, destinations)

	assert.ErrorIs(t, err, ErrKeptPending)
	job, err := LoadRebuild()
	assert.NoError(t, err)
	assert.NotNil(t, job)
	syncs, _ := enabled(t)
	assert.Len(t, syncs, 2, "everything stays held")
}

func TestResticChecksSkipTheDestinationsOfTheClonedBox(t *testing.T) {
	checksInTempDir(t)
	useCloneMarker(t)
	require.NoError(t, writeCloneMarker([]BackupSchedule{{Destination: "nas"}}, ""))
	checker := &fakeChecker{destinations: []string{"nas", "mine"}, kept: map[string]bool{"nas": true, "mine": true}}

	RunDueResticChecks(t.Context(), checkDay, checker)

	assert.Equal(t, []string{"mine"}, checker.checked)
}

func TestResticChecksWithoutAMarkerCheckEveryDestination(t *testing.T) {
	checksInTempDir(t)
	useCloneMarker(t)
	checker := &fakeChecker{destinations: []string{"nas", "mine"}, kept: map[string]bool{"nas": true, "mine": true}}

	RunDueResticChecks(t.Context(), checkDay, checker)

	assert.Equal(t, []string{"nas", "mine"}, checker.checked)
}

func TestResticChecksWithAnUnreadableMarkerSkipNothing(t *testing.T) {
	checksInTempDir(t)
	useCloneMarker(t)
	writeTo(t, CloneMarkerPath, "{")
	checker := &fakeChecker{destinations: []string{"nas"}, kept: map[string]bool{"nas": true}}

	RunDueResticChecks(t.Context(), checkDay, checker)

	assert.Equal(t, []string{"nas"}, checker.checked)
}

func TestTheMarkerHoldsTheDestinationTheCloneWasReadFrom(t *testing.T) {
	lister, destinations := closingBox(t)
	useCloneMarker(t)
	useVerificationSchedule(t)
	// no schedule of the clone names "nas", where it was read from
	require.NoError(t, SaveBackupSchedules([]BackupSchedule{{App: "blog", Destination: "offsite", Every: ScheduleDaily, At: "03:00", Enabled: true}}))
	_, err := updateRebuild(func(job *Rebuild) error { job.Mode = RebuildModeClone; return nil })
	require.NoError(t, err)

	_, err = CloseRebuild(lister, destinations)
	require.NoError(t, err)

	marker, err := LoadCloneMarker()
	require.NoError(t, err)
	require.NotNil(t, marker)
	assert.ElementsMatch(t, []string{"nas", "offsite"}, marker.Destinations)
}

func TestCloneRestoreSucceedsWhenTheTelemetryFileCannotBeParsed(t *testing.T) {
	data, _ := cloneBox(t)
	telemetry := path.Join(data, "telemetry.json")
	restorer := cloneBackup(t, telemetry)
	restorer.files = map[string]string{telemetry: `{`}

	_, err := restoreAsClone(restorer, &fakeUnits{}, true)

	assert.NoError(t, err)
}

func TestRecoverClearsTheTelemetryIDOfTheOtherBox(t *testing.T) {
	_, f := cutCloneBox(t)
	logInTempDir(t)
	telemetry := path.Join(systemDataRoot, "telemetry.json")
	writeTo(t, telemetry, `{"id":"abc"}`)

	f.RecoverAtStart()

	assert.JSONEq(t, `{"id":""}`, readFrom(t, telemetry))
}

func TestRecoverWithoutKeptListLeavesTheTelemetryAlone(t *testing.T) {
	f := newRebuildFixture(t)
	logInTempDir(t)
	telemetry := path.Join(systemDataRoot, "telemetry.json")
	writeTo(t, telemetry, `{"id":"abc"}`)
	require.NoError(t, saveRebuild(&Rebuild{Destination: "nas", BoxStamp: "box", Phase: RebuildPhaseBox}))

	f.RecoverAtStart()

	assert.JSONEq(t, `{"id":"abc"}`, readFrom(t, telemetry))
}

func TestKeepAsideCreatesTheKeptFolderForRootOnly(t *testing.T) {
	file := filepath.Join(keptBox(t), "a")
	writeTo(t, file, "mine")

	require.NoError(t, keepAside([]string{file}))

	info, err := os.Stat(cloneKeptDir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

func TestClosingAnUnreadableRebuildClosesItAsACloneWouldBe(t *testing.T) {
	lister, destinations := closingBox(t)
	useCloneMarker(t)
	useVerificationSchedule(t)
	require.NoError(t, SetVerificationSchedule(VerificationSchedule{Enabled: true, EveryDays: 7, At: "03:00"}))
	writeTo(t, RebuildPath, "{")

	paused, err := CloseRebuild(lister, destinations)
	require.NoError(t, err)

	kinds := map[string]int{}
	for _, p := range paused {
		kinds[p.Kind]++
	}
	assert.Equal(t, 1, kinds["verification"])
	verification, err := GetVerificationSchedule()
	require.NoError(t, err)
	assert.False(t, verification.Enabled)
	marker, err := LoadCloneMarker()
	require.NoError(t, err)
	require.NotNil(t, marker)
	assert.Contains(t, marker.Destinations, "nas")
}
