package service

import (
	"context"
	"os"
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
	assert.True(t, f.job().Apps[0].Data || f.job().Apps[1].Data, "the choice is kept in the document")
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
	assert.Len(t, units.started, 3)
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
	assert.Len(t, f.units.started, 3)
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
