package service

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (f *rebuildFixture) startMode(mode string, apps ...RebuildApp) error {
	return f.Start(context.Background(), RebuildRequest{Destination: "nas", BoxStamp: "box", Mode: mode, Apps: apps})
}

func TestCloneRunPassesCloneAndNoData(t *testing.T) {
	f := newRebuildFixture(t)
	var box SystemRestoreOptions
	noData := map[string]bool{}
	wasBox, wasApp := rebuildRestoreBox, rebuildRestoreApp
	rebuildRestoreBox = func(ctx context.Context, r BackupRestorer, u unitControl, opts SystemRestoreOptions) (RestoreReport, error) {
		box = opts

		return wasBox(ctx, r, u, opts)
	}
	rebuildRestoreApp = func(ctx context.Context, i *ComposeApp, d backupDocker, r BackupRestorer, in RestoreInstaller, opts RestoreOptions) (RestoreReport, error) {
		noData[opts.App] = opts.NoData

		return wasApp(ctx, i, d, r, in, opts)
	}
	require.NoError(t, f.startMode(RebuildModeClone, RebuildApp{Name: "blog", Stamp: "2026-11-20", Data: false}, RebuildApp{Name: "wiki", Stamp: "2026-11-10", Data: true}))

	assert.True(t, box.Clone)
	assert.Equal(t, map[string]bool{"blog": true, "wiki": false}, noData)
	data := map[string]bool{}
	for _, app := range f.job().Apps {
		data[app.Name] = app.Data
	}
	assert.Equal(t, map[string]bool{"blog": false, "wiki": true}, data, "the choice is kept in the document")
}

func TestRebuildModeIgnoresData(t *testing.T) {
	f := newRebuildFixture(t)
	var box SystemRestoreOptions
	var app RestoreOptions
	wasBox, wasApp := rebuildRestoreBox, rebuildRestoreApp
	rebuildRestoreBox = func(ctx context.Context, r BackupRestorer, u unitControl, opts SystemRestoreOptions) (RestoreReport, error) {
		box = opts

		return wasBox(ctx, r, u, opts)
	}
	rebuildRestoreApp = func(ctx context.Context, i *ComposeApp, d backupDocker, r BackupRestorer, in RestoreInstaller, opts RestoreOptions) (RestoreReport, error) {
		app = opts

		return wasApp(ctx, i, d, r, in, opts)
	}
	require.NoError(t, f.startMode("", RebuildApp{Name: "blog", Stamp: "2026-11-20", Data: false}))

	assert.False(t, box.Clone)
	assert.False(t, app.NoData)
}

// ordered records, at the first Start, whether the kept file is back
type orderedUnits struct {
	fakeUnits
	check   func() string
	atStart string
}

func (o *orderedUnits) Start(unit string) error {
	if o.atStart == "" {
		o.atStart = o.check()
	}

	return o.fakeUnits.Start(unit)
}

func cutCloneBox(t *testing.T) (string, *rebuildFixture) {
	f := newRebuildFixture(t)
	file := filepath.Join(keptBox(t), "db")
	writeTo(t, file, "mine")
	require.NoError(t, keepAside([]string{file}))
	writeTo(t, file, "theirs")
	require.NoError(t, saveRebuild(&Rebuild{Destination: "nas", BoxStamp: "box", Mode: RebuildModeClone, Phase: RebuildPhaseBox}))

	return file, f
}

func TestRecoverPutsKeptBackBeforeUnits(t *testing.T) {
	file, f := cutCloneBox(t)
	units := &orderedUnits{check: func() string { return readFrom(t, file) }}
	f.Units = units
	f.RecoverAtStart()

	assert.Equal(t, "mine", units.atStart)
	assert.Len(t, units.started, 2)
	assert.Equal(t, []string{"casaos-local-storage"}, units.restarted)
}

func TestRecoverKeepsStorageDownWhenPutBackFails(t *testing.T) {
	_, f := cutCloneBox(t)
	require.NoError(t, os.WriteFile(keptList(), []byte("{"), 0o600))
	f.RecoverAtStart()

	assert.ElementsMatch(t, []string{"casaos-user-service", "casaos"}, f.units.started)
	assert.Equal(t, RebuildPhaseInterrupted, f.job().Phase)
}

func TestRecoverPutsKeptBackWhenTheJobCannotBeRead(t *testing.T) {
	file, f := cutCloneBox(t)
	require.NoError(t, os.WriteFile(RebuildPath, []byte("{"), 0o600))
	f.RecoverAtStart()

	assert.Equal(t, "mine", readFrom(t, file))
	assert.Len(t, f.units.started, 2)
	assert.Equal(t, []string{"casaos-local-storage"}, f.units.restarted)
}

func TestValidateRebuildRefusesUnknownMode(t *testing.T) {
	f := newRebuildFixture(t)
	for _, mode := range []string{"", RebuildModeRebuild, RebuildModeClone} {
		assert.NoError(t, ValidateRebuild(context.Background(), f.Restorer, RebuildRequest{Destination: "nas", BoxStamp: "box", Mode: mode}), mode)
	}
	err := ValidateRebuild(context.Background(), f.Restorer, RebuildRequest{Destination: "nas", BoxStamp: "box", Mode: "copy"})
	assert.ErrorContains(t, err, "unknown mode")
}

func TestCloneAbsentDiskStillSkipsAppWithoutData(t *testing.T) {
	f := newRebuildFixture(t)
	require.NoError(t, f.startMode(RebuildModeClone, RebuildApp{Name: "film", Stamp: "2026-11-25", Data: false}))

	assert.Equal(t, RebuildAppSkipped, f.states()["film"])
}

// a retry of a failed clone app keeps the choice of its data
func TestResumeOfAFailedCloneAppKeepsData(t *testing.T) {
	f := newRebuildFixture(t)
	f.fails["wiki"] = errors.New("no image")
	var noData []bool
	wasApp := rebuildRestoreApp
	rebuildRestoreApp = func(ctx context.Context, i *ComposeApp, d backupDocker, r BackupRestorer, in RestoreInstaller, opts RestoreOptions) (RestoreReport, error) {
		if opts.App == "wiki" {
			noData = append(noData, opts.NoData)
		}

		return wasApp(ctx, i, d, r, in, opts)
	}
	require.NoError(t, f.startMode(RebuildModeClone, RebuildApp{Name: "wiki", Stamp: "2026-11-10", Data: true}))
	require.Equal(t, RebuildAppFailed, f.states()["wiki"])

	f.fails = map[string]error{}
	require.NoError(t, f.Resume())
	assert.Equal(t, []bool{false, false}, noData)
	assert.True(t, f.job().Apps[0].Data)
}

func TestRecoverPutsKeptBackWhateverThePhase(t *testing.T) {
	for name, setup := range map[string]func(*rebuildFixture){
		"failed": func(f *rebuildFixture) {
			require.NoError(t, saveRebuild(&Rebuild{Destination: "nas", BoxStamp: "box", Mode: RebuildModeClone, Phase: RebuildPhaseFailed}))
		},
		"no job": func(f *rebuildFixture) { require.NoError(t, removeRebuild()) },
	} {
		t.Run(name, func(t *testing.T) {
			file, f := cutCloneBox(t)
			setup(f)
			f.RecoverAtStart()

			assert.Equal(t, "mine", readFrom(t, file))
			assert.Equal(t, []string{"casaos", "casaos-user-service", "casaos-local-storage"}, f.units.stopped)
			assert.Len(t, f.units.started, 2)
			assert.Equal(t, []string{"casaos-local-storage"}, f.units.restarted)
		})
	}
}

func TestRecoverWithoutKeptListTouchesNothingInAFailedPhase(t *testing.T) {
	f := newRebuildFixture(t)
	require.NoError(t, saveRebuild(&Rebuild{Destination: "nas", BoxStamp: "box", Phase: RebuildPhaseFailed}))
	f.RecoverAtStart()

	assert.Empty(t, f.units.stopped)
	assert.Empty(t, f.units.started)
}

// breaksKeptList spoils the list of kept files while the restore runs, so the put-back fails.
type breaksKeptList struct{ *cloneRestorer }

func (b breaksKeptList) RestoreDirectory(ctx context.Context, destination, remotePath, hostPath string) error {
	if err := os.WriteFile(keptList(), []byte("{"), 0o600); err != nil {
		return err
	}

	return b.cloneRestorer.RestoreDirectory(ctx, destination, remotePath, hostPath)
}

func TestCloneRestoreNeverStartsStorageWhenPutBackFails(t *testing.T) {
	data, _ := cloneBox(t)
	db := path.Join(data, "db")
	writeTo(t, path.Join(db, "local-storage.db"), "mine")
	restorer := cloneBackup(t, db)
	units := &fakeUnits{}

	_, err := restoreAsClone(breaksKeptList{restorer}, units, true)

	assert.Error(t, err)
	assert.ElementsMatch(t, []string{"casaos-user-service", "casaos"}, units.started)
}

func TestRebuildKeepsTheNotesOfTheBox(t *testing.T) {
	f := newRebuildFixture(t)
	notes := []string{"the relay's place came back, but the box is not on it"}
	wasBox := rebuildRestoreBox
	rebuildRestoreBox = func(ctx context.Context, r BackupRestorer, u unitControl, opts SystemRestoreOptions) (RestoreReport, error) {
		report, err := wasBox(ctx, r, u, opts)
		report.Notes = notes

		return report, err
	}
	f.boxErr = errors.New("cut")
	require.NoError(t, f.start())
	require.Equal(t, RebuildPhaseFailed, f.job().Phase)
	assert.Equal(t, notes, f.job().BoxNotes, "kept when the box step fails")

	notes = nil
	require.NoError(t, f.Resume())
	assert.Empty(t, f.job().BoxNotes, "replaced at each pass")

	notes, f.boxErr = []string{"look at this"}, nil
	require.NoError(t, f.Resume())
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
	assert.Equal(t, []string{"look at this"}, f.job().BoxNotes, "kept when it succeeds")
}
