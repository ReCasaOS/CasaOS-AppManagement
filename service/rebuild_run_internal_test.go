package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rebuildFixture is a Rebuilder on fakes, run in the caller's goroutine.
type rebuildFixture struct {
	Rebuilder
	t     *testing.T
	units *fakeUnits
	conf  string
	log   []string
	// what each app restore answers; a missing name is a full restore
	reports map[string]RestoreReport
	fails   map[string]error
	boxErr  error
	// onApp runs before an app's restore answers
	onApp     func(name string)
	reinstall map[string]bool
	// token is what the destination in use must carry when an app is restored
	token string
	// modules are the names the box restore says the backup had
	modules []string
	vms     []heldVM
}

const restoredConf = "[casaos-backup-nas]\ntype = drive\ntoken = stale\n"

func newRebuildFixture(t *testing.T) *rebuildFixture {
	t.Helper()
	logInTempDir(t)
	useRebuildFile(t)
	useMounts(t, map[string]int64{"/": 1000, "/mnt/disk1": 1000})
	f := &rebuildFixture{t: t, units: &fakeUnits{}, reports: map[string]RestoreReport{}, fails: map[string]error{}, reinstall: map[string]bool{}, token: "fresh"}
	f.conf = filepath.Join(t.TempDir(), "rclone.conf")
	require.NoError(t, os.WriteFile(f.conf, []byte("[casaos-backup-nas]\ntype = drive\ntoken = fresh\n"), 0o600))

	source := destinationWith(t, map[string]BackupManifest{
		SystemBackupName + "/box": {},
		"blog/2026-11-20":         {Operations: []BackupOperation{folder("/DATA/AppData/blog"), folder("/DATA/Media")}},
		"wiki/2026-11-10":         {Operations: []BackupOperation{folder("/DATA/Media")}},
		"film/2026-11-25":         {Skipped: []BackupEntry{{Kind: BackupKindBind, Path: "/mnt/gone/films", Skip: "left out"}}},
	})
	f.Rebuilder = Rebuilder{
		Restorer: source, Units: f.units, RcloneConf: f.conf,
		Installed: func(context.Context) (map[string]*ComposeApp, error) {
			return map[string]*ComposeApp{"blog": {Name: "blog"}}, nil
		},
	}

	wasBox, wasApp, wasGo := rebuildRestoreBox, rebuildRestoreApp, goRebuild
	goRebuild = func(run func()) { run() }
	rebuildRestoreBox = func(_ context.Context, _ BackupRestorer, _ unitControl, opts SystemRestoreOptions) (RestoreReport, error) {
		f.log = append(f.log, "box "+opts.Stamp)
		// the box restore puts the old box's configuration over this one
		require.NoError(t, os.WriteFile(f.conf, []byte(restoredConf), 0o600))

		return RestoreReport{Modules: f.modules, VMs: f.vms}, f.boxErr
	}
	rebuildRestoreApp = func(_ context.Context, installed *ComposeApp, _ backupDocker, _ BackupRestorer, _ RestoreInstaller, opts RestoreOptions) (RestoreReport, error) {
		conf, err := os.ReadFile(f.conf)
		require.NoError(t, err)
		assert.Contains(t, string(conf), "token = "+f.token, "the destination is back before any app")
		f.log = append(f.log, "app "+opts.App+" "+opts.Stamp)
		f.reinstall[opts.App] = installed == nil
		if f.onApp != nil {
			f.onApp(opts.App)
		}

		return f.reports[opts.App], f.fails[opts.App]
	}
	t.Cleanup(func() { rebuildRestoreBox, rebuildRestoreApp, goRebuild = wasBox, wasApp, wasGo })

	return f
}

func (f *rebuildFixture) start(allowMissing ...string) error {
	return f.Start(context.Background(), RebuildRequest{
		Destination: "nas", BoxStamp: "box", AllowMissing: allowMissing,
		Apps: []RebuildApp{{Name: "blog", Stamp: "2026-11-20"}, {Name: "wiki", Stamp: "2026-11-10"}, {Name: "film", Stamp: "2026-11-25"}},
	})
}

func (f *rebuildFixture) job() *Rebuild {
	f.t.Helper()
	job, err := LoadRebuild()
	require.NoError(f.t, err)
	require.NotNil(f.t, job)

	return job
}

func (f *rebuildFixture) states() map[string]string {
	states := map[string]string{}
	for _, app := range f.job().Apps {
		states[app.Name] = app.State
	}

	return states
}

func TestARebuildRestoresTheBoxThenTheAppsOldestFirst(t *testing.T) {
	f := newRebuildFixture(t)
	require.NoError(t, f.start())

	assert.Equal(t, []string{"box box", "app wiki 2026-11-10", "app blog 2026-11-20"}, f.log)
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
	assert.Equal(t, map[string]string{"wiki": RebuildAppDone, "blog": RebuildAppDone, "film": RebuildAppSkipped}, f.states())
	assert.Contains(t, f.job().Apps[2].Reason, "/mnt/gone/films")
	assert.Equal(t, []string{"/DATA/Media"}, f.job().Shared)
	// put back before the box restore, which needs it after a cut, and after it
	assert.Equal(t, []string{"rclone", "rclone"}, f.units.restarted)
	assert.False(t, f.reinstall["blog"], "an app that is here is restored onto")
}

func TestAMissingDiskCanBeAllowed(t *testing.T) {
	f := newRebuildFixture(t)
	require.NoError(t, f.start("film"))
	assert.Equal(t, RebuildAppDone, f.states()["film"])
}

func TestOneAppFailingOrPartialDoesNotStopTheOthers(t *testing.T) {
	f := newRebuildFixture(t)
	f.fails["wiki"] = errors.New("the image is gone")
	f.reports["blog"] = RestoreReport{Missing: []BackupOperation{{Volume: "db"}}}
	require.NoError(t, f.start())

	job := f.job()
	assert.Equal(t, RebuildPhaseReport, job.Phase)
	assert.Equal(t, RebuildAppFailed, job.Apps[0].State)
	assert.Equal(t, "the image is gone", job.Apps[0].Reason)
	assert.Equal(t, RebuildAppPartial, job.Apps[1].State)
	assert.Equal(t, "db", job.Apps[1].Missing[0].Volume)

	// tried again: the failed and the partial are installed again from the backup
	f.fails, f.reports, f.log = map[string]error{}, map[string]RestoreReport{}, nil
	require.NoError(t, f.Resume())
	assert.Equal(t, []string{"app wiki 2026-11-10", "app blog 2026-11-20"}, f.log, "the box is not restored twice")
	assert.True(t, f.reinstall["blog"])
	assert.Equal(t, RebuildAppDone, f.states()["blog"])
}

func TestABoxThatDoesNotComeBackStopsEverything(t *testing.T) {
	f := newRebuildFixture(t)
	f.boxErr = errors.New("no manifest")
	require.NoError(t, f.start())

	assert.Equal(t, []string{"box box"}, f.log)
	assert.Equal(t, RebuildPhaseFailed, f.job().Phase)
	assert.Contains(t, f.job().Error, "no manifest")

	f.boxErr, f.log = nil, nil
	require.NoError(t, f.Resume())
	assert.Equal(t, "box box", f.log[0])
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
}

func TestAnUnreachableDestinationFailsEachAppAndReachesTheReport(t *testing.T) {
	f := newRebuildFixture(t)
	f.onApp = func(string) {}
	broken := f.Restorer.(fakeRebuildSource)
	f.Restorer = broken
	delete(broken.files, "blog/2026-11-20/"+ManifestFileName)
	delete(broken.files, "wiki/2026-11-10/"+ManifestFileName)
	require.NoError(t, f.start())

	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
	assert.Equal(t, RebuildAppFailed, f.states()["blog"])
	assert.Equal(t, RebuildAppFailed, f.states()["wiki"])
}

func TestAnAbortFinishesTheAppUnderWayAndSkipsTheRest(t *testing.T) {
	f := newRebuildFixture(t)
	f.onApp = func(name string) {
		if name == "wiki" {
			require.NoError(t, AbortRebuild())
		}
	}
	require.NoError(t, f.start())

	assert.Equal(t, []string{"box box", "app wiki 2026-11-10"}, f.log)
	assert.Equal(t, RebuildAppDone, f.states()["wiki"])
	assert.Equal(t, RebuildAppSkipped, f.states()["blog"])
	assert.Equal(t, "aborted", f.job().Apps[1].Reason)
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
}

func TestOnlyOneRebuildAtATime(t *testing.T) {
	f := newRebuildFixture(t)
	require.NoError(t, f.start())
	assert.ErrorIs(t, f.start(), ErrRebuildOpen)
}

func TestARebuildNeedsItsDestinationInRclone(t *testing.T) {
	f := newRebuildFixture(t)
	require.NoError(t, os.WriteFile(f.conf, []byte("[other]\n"), 0o600))
	assert.Error(t, f.start())
	job, err := LoadRebuild()
	assert.NoError(t, err)
	assert.Nil(t, job, "nothing was opened")
}

func TestACutDuringTheBoxIsSaidAndItsServicesStarted(t *testing.T) {
	f := newRebuildFixture(t)
	goRebuild = func(func()) {} // the process dies before doing anything
	require.NoError(t, f.start())
	require.Equal(t, RebuildPhaseBox, f.job().Phase)

	f.RecoverAtStart()
	assert.Equal(t, RebuildPhaseInterrupted, f.job().Phase)
	assert.Equal(t, []string{"casaos-local-storage", "casaos-user-service", "casaos"}, f.units.started)
	assert.Empty(t, f.log, "nothing resumes by itself")

	goRebuild = func(run func()) { run() }
	require.NoError(t, f.Resume())
	assert.Equal(t, "box box", f.log[0])
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
}

func TestACutDuringTheAppsResumesWithoutTheDoneOnes(t *testing.T) {
	f := newRebuildFixture(t)
	require.NoError(t, saveRebuild(&Rebuild{Destination: "nas", BoxStamp: "box", BoxDone: true, Phase: RebuildPhaseApps, Apps: []RebuildApp{
		{Name: "wiki", Stamp: "2026-11-10", State: RebuildAppDone},
		{Name: "blog", Stamp: "2026-11-20", State: RebuildAppRunning},
	}}))
	require.NoError(t, os.WriteFile(rebuildDestinationPath(), []byte("[casaos-backup-nas]\ntoken = fresh\n\n"), 0o600))

	assert.Error(t, f.Resume(), "a rebuild under way is not resumed")
	f.RecoverAtStart()
	assert.Empty(t, f.units.started, "the box was done")
	require.NoError(t, f.Resume())

	assert.Equal(t, []string{"app blog 2026-11-20"}, f.log)
	assert.True(t, f.reinstall["blog"])
}

// The daemon is not there the moment systemctl returns from its restart.
func TestTheRebuildWaitsForRcloneAfterRestartingIt(t *testing.T) {
	f := newRebuildFixture(t)
	wasWait, wasPause := rcloneWait, rclonePause
	rcloneWait, rclonePause = 50*time.Millisecond, time.Millisecond
	t.Cleanup(func() { rcloneWait, rclonePause = wasWait, wasPause })

	asked := 0
	f.Ready = func() error {
		asked++
		if asked%3 != 0 {
			return errors.New("the rclone daemon is not answering")
		}
		return nil
	}
	require.NoError(t, f.start())
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
	assert.GreaterOrEqual(t, asked, 6, "waited for after each restart")

	require.NoError(t, removeRebuild())
	f.Ready, f.log = func() error { return errors.New("never") }, nil
	require.NoError(t, f.start())
	assert.Equal(t, RebuildPhaseFailed, f.job().Phase)
	assert.Empty(t, f.log, "nothing is read through a daemon that is not there")
}

// An owner who signs in to the destination again before trying again keeps that sign-in.
func TestTryingAgainKeepsTheDestinationAsItIsNow(t *testing.T) {
	f := newRebuildFixture(t)
	f.fails["wiki"] = errors.New("the token expired")
	require.NoError(t, f.start())

	require.NoError(t, os.WriteFile(f.conf, []byte("[casaos-backup-nas]\ntype = drive\ntoken = repaired\n"), 0o600))
	f.fails, f.token = map[string]error{}, "repaired"
	require.NoError(t, f.Resume())
	assert.Equal(t, RebuildAppDone, f.states()["wiki"])
}

// Cut during the box restore, the file in place may be the old box's: the kept one is used.
func TestAfterACutOfTheBoxTheKeptDestinationIsUsed(t *testing.T) {
	f := newRebuildFixture(t)
	goRebuild = func(func()) {}
	require.NoError(t, f.start())
	require.NoError(t, os.WriteFile(f.conf, []byte(restoredConf), 0o600))
	f.RecoverAtStart()

	goRebuild = func(run func()) { run() }
	require.NoError(t, f.Resume())
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
}

// wiki is older than blog and both hold /DATA/Media: restored again alone, it would put
// its older copy over blog's.
func TestAnOlderAppTriedAgainHasTheNewerSharersRestoredAfterIt(t *testing.T) {
	f := newRebuildFixture(t)
	f.fails["wiki"] = errors.New("no image")
	require.NoError(t, f.start())

	f.fails, f.log = map[string]error{}, nil
	require.NoError(t, f.Resume())
	assert.Equal(t, []string{"app wiki 2026-11-10", "app blog 2026-11-20"}, f.log)
	assert.False(t, f.reinstall["blog"], "blog was whole: only its data is put back")
	assert.Equal(t, []string{"/DATA/Media"}, f.job().Shared)
}

func TestAnUnreadableRebuildStartsTheServicesAtStart(t *testing.T) {
	f := newRebuildFixture(t)
	require.NoError(t, os.WriteFile(RebuildPath, []byte("{"), 0o600))
	f.RecoverAtStart()
	assert.Equal(t, []string{"casaos-local-storage", "casaos-user-service", "casaos"}, f.units.started)
}
