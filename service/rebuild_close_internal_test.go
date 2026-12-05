package service

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closingBox is a box just rebuilt: two syncs, schedules for its apps and itself.
func closingBox(t *testing.T) (lister backupLister, destinations func() ([]string, error)) {
	t.Helper()
	syncBox(t)
	schedulerInTempDir(t)
	useRebuildFile(t)
	require.NoError(t, writeSyncTasks([]SyncTask{dueTask("1", "photos"), dueTask("2", "docs")}))
	schedule := func(app, destination string) BackupSchedule {
		return BackupSchedule{App: app, Destination: destination, Every: ScheduleDaily, At: "03:00", Enabled: true}
	}
	require.NoError(t, SaveBackupSchedules([]BackupSchedule{
		schedule(SystemBackupName, "nas"), schedule("blog", "nas"), schedule("wiki", "nas"),
		schedule("other", "nas"), schedule("other", "gone"), schedule("other", "locked"), schedule("other", "down"),
	}))
	require.NoError(t, saveRebuild(&Rebuild{Destination: "nas", Phase: RebuildPhaseReport, BoxDone: true, Apps: []RebuildApp{
		{Name: "blog", State: RebuildAppDone}, {Name: "wiki", State: RebuildAppPartial},
	}}))
	require.NoError(t, writeSecret(rebuildDestinationPath(), []byte("[x]\n")))

	return lockedLister{runs: map[string][]string{"nas": {"blog"}, "locked": {"casaos-restic"}}},
		func() ([]string, error) { return []string{"nas", "locked", "down"}, nil }
}

// lockedLister answers per destination; one it does not know cannot be reached.
type lockedListerRuns = map[string][]string

type lockedLister struct{ runs lockedListerRuns }

func (l lockedLister) Runs(destination, _ string) ([]string, error) {
	runs, ok := l.runs[destination]
	if !ok {
		return nil, errors.New("unreachable")
	}

	return runs, nil
}

func enabled(t *testing.T) (syncs, schedules []string) {
	t.Helper()
	tasks, err := SyncTasks()
	require.NoError(t, err)
	for _, task := range tasks {
		if task.Enabled {
			syncs = append(syncs, task.Name)
		}
	}
	all, err := BackupSchedules()
	require.NoError(t, err)
	for _, s := range all {
		if s.Enabled {
			schedules = append(schedules, s.App+"@"+s.Destination)
		}
	}

	return syncs, schedules
}

func TestClosingTheReportLeavesRiskyTasksPaused(t *testing.T) {
	lister, destinations := closingBox(t)

	planned, err := PlannedPauses(lister, destinations)
	require.NoError(t, err)
	assert.Len(t, planned, 6)
	syncs, schedules := enabled(t)
	assert.Len(t, syncs, 2, "planning writes nothing")
	assert.Len(t, schedules, 7)

	paused, err := CloseRebuild(lister, destinations)
	require.NoError(t, err)
	assert.Equal(t, planned, paused)
	syncs, schedules = enabled(t)
	assert.Empty(t, syncs)
	assert.Equal(t, []string{"casaos-system@nas", "blog@nas", "other@nas"}, schedules)

	job, err := LoadRebuild()
	assert.NoError(t, err)
	assert.Nil(t, job)
	_, err = os.Stat(rebuildDestinationPath())
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestARebuildUnderWayIsNotClosed(t *testing.T) {
	lister, destinations := closingBox(t)
	_, err := updateRebuild(func(job *Rebuild) error { job.Phase = RebuildPhaseApps; return nil })
	require.NoError(t, err)

	_, err = CloseRebuild(lister, destinations)
	assert.Error(t, err)
	job, err := LoadRebuild()
	assert.NoError(t, err)
	assert.NotNil(t, job)
}

func TestNothingComesBackWhenAPauseCannotBeWritten(t *testing.T) {
	lister, destinations := closingBox(t)
	was := SyncTasksPath
	// a file where a folder is needed: the write fails
	blocked := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocked, nil, 0o600))
	content, err := os.ReadFile(was)
	require.NoError(t, err)
	readOnly := filepath.Join(t.TempDir(), "tasks.json")
	require.NoError(t, os.WriteFile(readOnly, content, 0o600))
	require.NoError(t, os.Mkdir(readOnly+".tmp", 0o700))
	SyncTasksPath = readOnly
	t.Cleanup(func() { SyncTasksPath = was })

	_, err = CloseRebuild(lister, destinations)
	assert.Error(t, err)
	job, err := LoadRebuild()
	assert.NoError(t, err)
	assert.NotNil(t, job, "still open: nothing runs")
}

// A document nobody can read holds everything: closing it is the way out, with everything
// paused since nothing says what came back.
func TestClosingAnUnreadableRebuildPausesEverything(t *testing.T) {
	lister, destinations := closingBox(t)
	useCloneMarker(t)
	useVerificationSchedule(t)
	require.NoError(t, os.WriteFile(RebuildPath, []byte("{"), 0o600))

	_, err := CloseRebuild(lister, destinations)
	require.NoError(t, err)
	syncs, schedules := enabled(t)
	assert.Empty(t, syncs)
	assert.Empty(t, schedules)
	assert.False(t, rebuildHolds())
}

func TestThereIsNothingToCloseWithoutARebuild(t *testing.T) {
	useRebuildFile(t)
	_, err := CloseRebuild(lockedLister{}, func() ([]string, error) { return nil, nil })
	assert.ErrorIs(t, err, ErrNoRebuild)
}
