package service

import (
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
