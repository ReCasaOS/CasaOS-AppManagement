package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useCloneMarker gives a test a marker file of its own.
func useCloneMarker(t *testing.T) {
	t.Helper()
	was := CloneMarkerPath
	CloneMarkerPath = filepath.Join(t.TempDir(), "clone.json")
	t.Cleanup(func() { CloneMarkerPath = was })
}

func useVerificationSchedule(t *testing.T) {
	t.Helper()
	was := VerificationSchedulePath
	VerificationSchedulePath = filepath.Join(t.TempDir(), "verification-schedule.json")
	t.Cleanup(func() { VerificationSchedulePath = was })
}

func TestClosePausesEverythingInCloneMode(t *testing.T) {
	lister, destinations := closingBox(t)
	useCloneMarker(t)
	useVerificationSchedule(t)
	on := func(app, destination string) BackupSchedule {
		return BackupSchedule{App: app, Destination: destination, Every: ScheduleDaily, At: "03:00", Enabled: true}
	}
	require.NoError(t, SaveBackupSchedules([]BackupSchedule{on(SystemBackupName, "nas"), on("blog", "nas"), on("wiki", "offsite")}))
	require.NoError(t, SetVerificationSchedule(VerificationSchedule{Enabled: true, EveryDays: 7, At: "03:00"}))
	_, err := updateRebuild(func(job *Rebuild) error {
		job.Mode = RebuildModeClone
		job.Apps = []RebuildApp{{Name: "blog", State: RebuildAppDone}, {Name: "wiki", State: RebuildAppDone}}

		return nil
	})
	require.NoError(t, err)

	paused, err := CloseRebuild(lister, destinations)
	require.NoError(t, err)

	kinds := map[string]int{}
	for _, p := range paused {
		kinds[p.Kind]++
		if p.Kind == "backup" {
			assert.Equal(t, cloneOffReason, p.Reason)
		}
	}
	assert.Equal(t, map[string]int{"backup": 3, "sync": 2, "verification": 1}, kinds)

	syncs, schedules := enabled(t)
	assert.Empty(t, syncs)
	assert.Empty(t, schedules)
	verification, err := GetVerificationSchedule()
	require.NoError(t, err)
	assert.False(t, verification.Enabled)

	marker, err := LoadCloneMarker()
	require.NoError(t, err)
	require.NotNil(t, marker)
	assert.Equal(t, []string{"nas", "offsite"}, marker.Destinations)
	assert.False(t, marker.At.IsZero())
	job, err := LoadRebuild()
	assert.NoError(t, err)
	assert.Nil(t, job)
}

func TestCloseKeepsTheJobWhenTheMarkerCannotBeWritten(t *testing.T) {
	lister, destinations := closingBox(t)
	useCloneMarker(t)
	useVerificationSchedule(t)
	require.NoError(t, os.Mkdir(CloneMarkerPath+".tmp", 0o700))
	_, err := updateRebuild(func(job *Rebuild) error { job.Mode = RebuildModeClone; return nil })
	require.NoError(t, err)

	_, err = CloseRebuild(lister, destinations)
	assert.Error(t, err)
	job, err := LoadRebuild()
	assert.NoError(t, err)
	assert.NotNil(t, job)
}

func TestCloseRebuildModeUnchanged(t *testing.T) {
	lister, destinations := closingBox(t)
	useCloneMarker(t)
	useVerificationSchedule(t)
	require.NoError(t, SetVerificationSchedule(VerificationSchedule{Enabled: true, EveryDays: 7, At: "03:00"}))

	paused, err := CloseRebuild(lister, destinations)
	require.NoError(t, err)
	for _, p := range paused {
		assert.NotEqual(t, "verification", p.Kind)
	}
	_, schedules := enabled(t)
	assert.Contains(t, schedules, "blog@nas", "a done app's schedule to a usable destination stays on")
	verification, err := GetVerificationSchedule()
	require.NoError(t, err)
	assert.True(t, verification.Enabled)
	marker, err := LoadCloneMarker()
	assert.NoError(t, err)
	assert.Nil(t, marker)
	_, err = os.Stat(CloneMarkerPath)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestCloneGuard(t *testing.T) {
	marker := &CloneMarker{Destinations: []string{"nas"}}
	off := []BackupSchedule{{App: "blog", Destination: "nas"}}
	on := []BackupSchedule{{App: "blog", Destination: "nas", Enabled: true}}
	elsewhere := []BackupSchedule{{App: "blog", Destination: "mine", Enabled: true}}

	for name, c := range map[string]struct {
		before, after []BackupSchedule
		marker        *CloneMarker
		confirmed     bool
		refused       bool
	}{
		"no marker":           {off, on, nil, false, false},
		"enabling a marked":   {off, on, marker, false, true},
		"a new one, enabled":  {nil, on, marker, false, true},
		"confirmed":           {off, on, marker, true, false},
		"already on before":   {on, on, marker, false, false},
		"another destination": {off, elsewhere, marker, false, false},
		"switching one off":   {on, off, marker, false, false},
	} {
		err := cloneGuard(c.before, c.after, c.marker, c.confirmed)
		if c.refused {
			assert.ErrorIs(t, err, ErrCloneSharedDestination, name)
		} else {
			assert.NoError(t, err, name)
		}
	}
}
