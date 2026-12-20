package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/moby/moby/api/types/container"
	"gotest.tools/v3/assert"
)

func linksInTempDir(t *testing.T, links map[string][]string) {
	t.Helper()
	holdNoteInTempDir(t)
	logInTempDir(t)

	was := BackupStopWithPath
	BackupStopWithPath = filepath.Join(t.TempDir(), "stop-with.json")
	t.Cleanup(func() { BackupStopWithPath = was })

	if links != nil {
		assert.NilError(t, SetBackupStopWith(links))
	}
}

func TestLinkedAppsAreKeptOnceAndSorted(t *testing.T) {
	linksInTempDir(t, nil)

	got, err := BackupStopWith()
	assert.NilError(t, err, "no file is no link")
	assert.Equal(t, len(got), 0)

	many := make([]string, maxLinkedApps+1)
	for i := range many {
		many[i] = "app"
	}
	for _, bad := range []map[string][]string{
		{"redis": {"redis"}},
		{"redis": {SystemBackupName}},
		{SystemBackupName: {"redis"}},
		{"redis": {""}},
		{"": {"redis"}},
		{"redis": {"a\nb"}},
		{"redis": {strings.Repeat("a", maxLinkedAppName+1)}},
		{"redis": many},
	} {
		assert.Assert(t, errors.Is(SetBackupStopWith(bad), ErrInvalidBackupStopWith), "%v", bad)
	}

	assert.NilError(t, SetBackupStopWith(map[string][]string{"redis": {"freshrss", "aiometadata", "freshrss"}, "postgres": {}}))
	got, err = BackupStopWith()
	assert.NilError(t, err)
	assert.DeepEqual(t, got, map[string][]string{"redis": {"aiometadata", "freshrss"}})
}

func TestAnUninstalledAppLeavesTheLinksOnBothSides(t *testing.T) {
	linksInTempDir(t, map[string][]string{"redis": {"freshrss", "submaker"}, "freshrss": {"submaker"}, "postgres": {"freshrss"}})

	assert.NilError(t, forgetBackupStopWith("freshrss"))
	got, err := BackupStopWith()
	assert.NilError(t, err)
	assert.DeepEqual(t, got, map[string][]string{"redis": {"submaker"}})
}

// journal is the one list of what happened to the containers and the copy, in order: what
// each app did alone would not show an app started before the one it uses.
type journal struct {
	did       []string
	failStop  string
	failStart string
	// onStop is called before each stop
	onStop func(id string)
}

func (j *journal) StopContainer(id string) error {
	if j.onStop != nil {
		j.onStop(id)
	}
	if j.failStop == id {
		return errors.New("daemon said no")
	}
	j.did = append(j.did, "stop "+id)

	return nil
}

func (j *journal) StartContainer(id string) error {
	if j.failStart == id {
		return errors.New("port already bound")
	}
	j.did = append(j.did, "start "+id)

	return nil
}

func (j *journal) VolumeMountpoints(context.Context, string, []string) map[string]string {
	return demoMountpoints()
}

func (j *journal) String() string { return strings.Join(j.did, ", ") }

// journalCopier notes the copy once, whatever number of files it takes.
type journalCopier struct {
	journal *journal
	fail    error
	onCopy  func()
}

func (c *journalCopier) copy() error {
	if !slices.Contains(c.journal.did, "copy") {
		c.journal.did = append(c.journal.did, "copy")
		if c.onCopy != nil {
			c.onCopy()
		}
	}

	return c.fail
}

func (c *journalCopier) CopyDirectory(context.Context, string, string, string) error { return c.copy() }
func (c *journalCopier) CopyFile(context.Context, string, string, string) error      { return c.copy() }

// installed answers for the box: the apps named that it has, each with its containers.
func installed(apps ...linkedApp) func(context.Context, []string) ([]linkedApp, error) {
	return func(_ context.Context, names []string) ([]linkedApp, error) {
		found := []linkedApp{}
		for _, name := range names {
			for _, app := range apps {
				if app.name == name {
					found = append(found, app)
				}
			}
		}

		return found, nil
	}
}

func linkedOptions(linked func(context.Context, []string) ([]linkedApp, error)) BackupOptions {
	return BackupOptions{Destination: "offsite", Stamp: restoreStamp, HoldStill: true, Containers: running("demo1"), Linked: linked}
}

func nothingHeld(t *testing.T) {
	t.Helper()
	assert.DeepEqual(t, RunningOperations(), []AppOperation{})
	held, err := readHeld()
	assert.NilError(t, err)
	assert.Equal(t, len(held), 0, "nothing for a startup to start back")
}

func TestLinkedAppsStopBeforeTheAppAndStartAfterIt(t *testing.T) {
	linksInTempDir(t, map[string][]string{"demo": {"aiometadata", "freshrss", "gone"}})
	app, _ := appWithOneBindAndOneVolume(t)
	j := &journal{}

	var during []AppOperation
	copier := &journalCopier{journal: j, onCopy: func() {
		during = RunningOperations()
		assert.Equal(t, StoppedForCopyOf("freshrss"), "demo")
		assert.Equal(t, StoppedForCopyOf("demo"), "")
		assertBusy(t, HeldForCopy("demo"))
		assertBusy(t, HeldForCopy("freshrss"))
		assert.ErrorContains(t, HeldForCopy("freshrss"), "stopped while an app it is linked to is backed up")
		assert.NilError(t, HeldForCopy("other"))
	}}

	manifest, err := RunBackup(context.Background(), app, j, copier, linkedOptions(installed(
		linkedApp{name: "aiometadata", containers: running("a1", "a2")},
		linkedApp{name: "freshrss", containers: running("f1")},
	)))
	assert.NilError(t, err)
	assert.Equal(t, j.String(), "stop a1, stop a2, stop f1, stop demo1, copy, start demo1, start f1, start a2, start a1")
	assert.DeepEqual(t, manifest.AlsoStopped, []string{"aiometadata", "freshrss"})
	assert.Equal(t, len(manifest.NotStopped), 0, "an app that is gone is nobody's problem")
	assert.DeepEqual(t, during, []AppOperation{{"aiometadata", linkedBackupKind}, {"demo", "backup"}, {"freshrss", linkedBackupKind}})
	nothingHeld(t)
	assert.Equal(t, StoppedForCopyOf("freshrss"), "")
	assert.NilError(t, HeldForCopy("freshrss"))
}

func TestLinkedAppsComeBackWhateverHappens(t *testing.T) {
	two := installed(linkedApp{name: "a", containers: running("a1")}, linkedApp{name: "b", containers: running("b1", "b2")})

	for _, tc := range []struct {
		name    string
		journal journal
		copy    error
		want    string
		stopped []string
		missed  []string
		fails   bool
	}{
		{
			name: "the copy fails", copy: errors.New("destination full"), fails: true,
			want: "stop a1, stop b1, stop b2, stop demo1, copy, start demo1, start b2, start b1, start a1", stopped: []string{"a", "b"},
		},
		{
			name: "a linked app stops half-way: it comes back at once and the copy goes on", journal: journal{failStop: "b2"},
			want: "stop a1, stop b1, start b2, start b1, stop demo1, copy, start demo1, start a1", stopped: []string{"a"}, missed: []string{"b"},
		},
		{
			name: "the app itself does not stop", journal: journal{failStop: "demo1"}, fails: true,
			want: "stop a1, stop b1, stop b2, start demo1, start b2, start b1, start a1", stopped: []string{"a", "b"},
		},
		{
			name: "the app itself does not come back", journal: journal{failStart: "demo1"},
			want: "stop a1, stop b1, stop b2, stop demo1, copy, start b2, start b1, start a1", stopped: []string{"a", "b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			linksInTempDir(t, map[string][]string{"demo": {"a", "b"}})
			app, _ := appWithOneBindAndOneVolume(t)

			manifest, err := RunBackup(context.Background(), app, &tc.journal, &journalCopier{journal: &tc.journal, fail: tc.copy}, linkedOptions(two))
			assert.Equal(t, err != nil, tc.fails, "%v", err)
			assert.Equal(t, tc.journal.String(), tc.want)
			assert.DeepEqual(t, manifest.AlsoStopped, tc.stopped)
			assert.DeepEqual(t, manifest.NotStopped, tc.missed)
			assert.DeepEqual(t, RunningOperations(), []AppOperation{})
		})
	}
}

// Stopped from the interface while the linked apps go down: those that are down come back.
func TestACancelledBackupGivesTheLinkedAppsBack(t *testing.T) {
	linksInTempDir(t, map[string][]string{"demo": {"a", "b"}})
	app, _ := appWithOneBindAndOneVolume(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	j := &journal{onStop: func(string) { cancel() }}

	_, err := RunBackup(ctx, app, j, &journalCopier{journal: j}, linkedOptions(installed(
		linkedApp{name: "a", containers: running("a1")}, linkedApp{name: "b", containers: running("b1")},
	)))
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, j.String(), "stop a1, start a1")
	nothingHeld(t)
}

func TestWhatIsNotStoppedWithAnApp(t *testing.T) {
	linksInTempDir(t, map[string][]string{"demo": {"busy", "dns", "off"}, "off": {"indirect"}})
	app, _ := appWithOneBindAndOneVolume(t)
	holding(t, "busy")
	j := &journal{}

	manifest, err := RunBackup(context.Background(), app, j, &journalCopier{journal: j}, linkedOptions(installed(
		linkedApp{name: "busy", containers: running("busy1")},
		linkedApp{name: "dns", dns: true, containers: running("dns1")},
		linkedApp{name: "off", containers: func(context.Context) (map[string][]codegen.ContainerSummary, error) {
			return lists([2]string{"off1", "exited"}), nil
		}},
		linkedApp{name: "indirect", containers: running("i1")},
	)))
	assert.NilError(t, err)
	assert.Equal(t, j.String(), "stop demo1, copy, start demo1")
	assert.Equal(t, len(manifest.AlsoStopped), 0)
	assert.DeepEqual(t, manifest.NotStopped, []string{"busy", "dns"})
}

// Nothing goes down for a copy that does not stop the app, or for an app that is off.
func TestNoLinkedAppStopsWhenTheAppDoesNot(t *testing.T) {
	off := func(context.Context) (map[string][]codegen.ContainerSummary, error) {
		return lists([2]string{"demo1", "exited"}), nil
	}
	for name, change := range map[string]func(*ComposeApp, *BackupOptions){
		"copied running": func(_ *ComposeApp, opts *BackupOptions) { opts.HoldStill = false },
		"off":            func(_ *ComposeApp, opts *BackupOptions) { opts.Containers = off },
		"answers DNS": func(app *ComposeApp, _ *BackupOptions) {
			service := app.Services["app"]
			service.Ports = []types.ServicePortConfig{{Target: 53, Published: "53", Protocol: "udp"}}
			app.Services["app"] = service
		},
	} {
		t.Run(name, func(t *testing.T) {
			linksInTempDir(t, map[string][]string{"demo": {"a"}})
			app, _ := appWithOneBindAndOneVolume(t)
			opts := linkedOptions(installed(linkedApp{name: "a", containers: running("a1")}))
			change(app, &opts)
			j := &journal{}

			_, err := RunBackup(context.Background(), app, j, &journalCopier{journal: j}, opts)
			assert.NilError(t, err)
			assert.Equal(t, j.String(), "copy")
		})
	}
}

// Two apps linked to each other, copied at the same time: each finds the other busy, and
// neither waits for it.
func TestTwoAppsLinkedToEachOtherDoNotWaitForEachOther(t *testing.T) {
	linksInTempDir(t, map[string][]string{"demo": {"other"}, "other": {"demo"}})
	app, _ := appWithOneBindAndOneVolume(t)
	other, _ := appWithOneBindAndOneVolume(t)
	other.Name = "other"
	both := installed(linkedApp{name: "demo", containers: running("demo1")}, linkedApp{name: "other", containers: running("other1")})

	inner, outer := &journal{}, &journal{}
	done := make(chan error, 1)
	copier := &journalCopier{journal: outer, onCopy: func() {
		opts := linkedOptions(both)
		opts.Containers = running("other1")
		go func() {
			_, err := RunBackup(context.Background(), other, inner, &journalCopier{journal: inner}, opts)
			done <- err
		}()
		// "other" is stopped for this copy, so its own waits
		time.Sleep(2 * howOftenToAskAgain)
		assert.Equal(t, inner.String(), "")
	}}

	_, err := RunBackup(context.Background(), app, outer, copier, linkedOptions(both))
	assert.NilError(t, err)
	select {
	case err := <-done:
		assert.NilError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the second backup never ran")
	}
	assert.Equal(t, outer.String(), "stop other1, stop demo1, copy, start demo1, start other1")
	assert.Equal(t, inner.String(), "stop demo1, stop other1, copy, start other1, start demo1")
}

// An app's own backup outlasts the patience it has for anything else; only a backup does.
func TestABackupOutwaitsTheCopyItsAppIsStoppedFor(t *testing.T) {
	end, err := Begin("freshrss", linkedBackupKind)
	assert.NilError(t, err)
	t.Cleanup(end)

	_, err = beginWaiting(context.Background(), "freshrss", "global variables", 0)
	assertBusy(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 2*howOftenToAskAgain)
	defer cancel()
	_, err = beginWaiting(ctx, "freshrss", "backup", 0)
	assertBusy(t, err)
	assert.Assert(t, ctx.Err() != nil, "it gave up before its context did")
}

func TestTheLinkedAppsWaitUntilTheAppIsHealthy(t *testing.T) {
	was := linkedPatience
	linkedPatience = 10 * time.Second
	t.Cleanup(func() { linkedPatience = was })
	linksInTempDir(t, map[string][]string{"demo": {"a"}})
	app, _ := appWithOneBindAndOneVolume(t)
	j := &journal{}

	states := []codegen.ContainerSummary{
		{ID: "demo1", State: container.StateRunning}, // before the copy
		{ID: "demo1", State: container.StateRestarting},
		{ID: "demo1", State: container.StateRunning, Health: container.Starting},
		{ID: "demo1", State: container.StateRunning, Health: container.Healthy},
	}
	opts := linkedOptions(installed(linkedApp{name: "a", containers: running("a1")}))
	opts.Containers = func(context.Context) (map[string][]codegen.ContainerSummary, error) {
		state := states[0]
		states = states[1:]
		j.did = append(j.did, string(state.State)+" "+string(state.Health))

		return map[string][]codegen.ContainerSummary{"app": {state}}, nil
	}

	_, err := RunBackup(context.Background(), app, j, &journalCopier{journal: j}, opts)
	assert.NilError(t, err)
	assert.Equal(t, j.String(), "running , stop a1, stop demo1, copy, start demo1, restarting , running starting, running healthy, start a1")
}

func TestTheLinkedAppsStartWhenTheAppIsNeverReady(t *testing.T) {
	linksInTempDir(t, map[string][]string{"demo": {"a"}})
	app, _ := appWithOneBindAndOneVolume(t)
	j := &journal{}
	opts := linkedOptions(installed(linkedApp{name: "a", containers: running("a1")}))
	opts.Containers = func(context.Context) (map[string][]codegen.ContainerSummary, error) {
		return map[string][]codegen.ContainerSummary{"app": {{ID: "demo1", State: container.StateRunning, Health: container.Unhealthy}}}, nil
	}

	_, err := RunBackup(context.Background(), app, j, &journalCopier{journal: j}, opts)
	assert.NilError(t, err)
	assert.Equal(t, j.String(), "stop a1, stop demo1, copy, start demo1, start a1")
}

func TestContainersReady(t *testing.T) {
	one := func(c codegen.ContainerSummary) map[string][]codegen.ContainerSummary {
		c.ID = "c1"

		return map[string][]codegen.ContainerSummary{"app": {c, {ID: "never-ran", State: container.StateExited, ExitCode: 1}}}
	}
	for _, tc := range []struct {
		name           string
		lists          map[string][]codegen.ContainerSummary
		ready, checked bool
	}{
		{"healthy", one(codegen.ContainerSummary{State: "running", Health: container.Healthy}), true, true},
		{"no health check", one(codegen.ContainerSummary{State: "running"}), true, false},
		{"a one-shot that ended", one(codegen.ContainerSummary{State: "exited"}), true, true},
		{"crashed", one(codegen.ContainerSummary{State: "exited", ExitCode: 1}), false, false},
		{"starting", one(codegen.ContainerSummary{State: "running", Health: container.Starting}), false, false},
		{"not there", nil, false, true},
	} {
		ready, checked := containersReady(tc.lists, []string{"c1"})
		assert.Equal(t, ready, tc.ready, tc.name)
		if ready {
			assert.Equal(t, checked, tc.checked, tc.name)
		}
	}
}

// The service dies during the copy. What it left down comes back in the order a release would
// have used, not by name: "a-redis" sorts first and was stopped last, "b" the other way round.
func TestAStartupBringsTheAppBackBeforeThoseLinkedToIt(t *testing.T) {
	for _, names := range [][]string{{"z-client", "a-redis"}, {"a-client", "z-redis"}} {
		holdNoteInTempDir(t)
		for i, name := range names {
			_, err := holdApp(context.Background(), &fakeDocker{}, name, lists([2]string{name, "running"}))
			assert.NilError(t, err)
			held, err := readHeld()
			assert.NilError(t, err)
			record := held[name]
			record.Since = time.Date(2026, 12, 20, 3, 0, i, 0, time.UTC)
			held[name] = record
			assert.NilError(t, writeHeld(held))
		}

		next := &fakeDocker{}
		RecoverHeldApps(next)
		assert.DeepEqual(t, next.started, []string{names[1], names[0]})
	}
}

// A list that cannot be read stops no app, and no backup either.
func TestUnreadableLinksDoNotStopTheBackup(t *testing.T) {
	linksInTempDir(t, nil)
	assert.NilError(t, os.WriteFile(BackupStopWithPath, []byte("{"), 0o600))
	app, _ := appWithOneBindAndOneVolume(t)
	j := &journal{}

	_, err := RunBackup(context.Background(), app, j, &journalCopier{journal: j}, linkedOptions(nil))
	assert.NilError(t, err)
	assert.Equal(t, j.String(), "stop demo1, copy, start demo1")
}

// The run log says which apps went down with the one copied, and which did not.
func TestTheRunLogNamesTheLinkedApps(t *testing.T) {
	record := BackupRunRecord{App: "redis"}
	finishBackupRecordWith(&record, BackupManifest{AlsoStopped: []string{"a"}, NotStopped: []string{"b"}}, nil, func(BackupRunRecord) error { return nil })
	assert.DeepEqual(t, record.AlsoStopped, []string{"a"})
	assert.DeepEqual(t, record.NotStopped, []string{"b"})
}

func TestARunNowIsRefusedForAnAppStoppedWithAnother(t *testing.T) {
	schedulerInTempDir(t)
	assert.NilError(t, SaveBackupSchedules([]BackupSchedule{daily(time.Time{})}))
	end, err := Begin("nextcloud", linkedBackupKind)
	assert.NilError(t, err)
	t.Cleanup(end)

	result, err := ForceSchedules(context.Background(), ForceRequest{App: "nextcloud"}, &fakeRunner{})
	assert.NilError(t, err)
	assert.Equal(t, len(result.Started), 0)
	assert.Equal(t, len(result.Refused), 1)
	assert.Equal(t, result.Refused[0].Reason, linkedBusyReason)
}

// A copy can last hours: the tick goes on to the others, and the slot is not spent.
func TestATickLeavesAnAppStoppedForAnothersCopyForLater(t *testing.T) {
	schedulerInTempDir(t)
	freshrss := daily(time.Time{})
	freshrss.App, freshrss.HoldStill = "freshrss", true
	other := daily(time.Time{})
	other.App, other.HoldStill = "other", true
	assert.NilError(t, SaveBackupSchedules([]BackupSchedule{freshrss, other}))

	end, err := beginLinked("freshrss", "redis")
	assert.NilError(t, err)
	t.Cleanup(end)

	runner := &fakeRunner{}
	RunDueBackups(context.Background(), at(10, 7, 0), runner)
	assert.Equal(t, len(runner.ran), 1, "only the app nobody holds")

	end()
	RunDueBackups(context.Background(), at(10, 7, 1), runner)
	assert.Equal(t, len(runner.ran), 2, "the next tick finds the slot unrun")
}

// An app backed up live, or about to be backed up by the tick, is marked, not held: stopping it
// would make its own backup wait for the whole of another's copy.
func TestAMarkedAppIsNotStoppedWithAnother(t *testing.T) {
	done := markInProgress("freshrss", "backup")
	defer done()

	_, err := beginLinked("freshrss", "redis")
	assertBusy(t, err)
	done()

	end, err := beginLinked("freshrss", "redis")
	assert.NilError(t, err)
	end()
}
