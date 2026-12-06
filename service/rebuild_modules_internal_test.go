package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeAssistant plays the module assistant: each Start takes the next scripted run of
// "<verb> <name>" (a run that ended well when none is scripted) and Look answers it.
type fakeAssistant struct {
	starts, stops []string
	script        map[string][]moduleRun
	byNonce       map[string]moduleRun
	nameOf        map[string]string
	units         map[string]string
	startErr      map[string]error
	// startFails is how many more starts of "<verb> <name>" fail
	startFails map[string]int
	onStart       func(verb, name string)
	// afterStop is what a run that never ends says once its unit is stopped
	afterStop map[string]moduleRun
}

func newFakeAssistant() *fakeAssistant {
	return &fakeAssistant{script: map[string][]moduleRun{}, byNonce: map[string]moduleRun{}, nameOf: map[string]string{}, units: map[string]string{}, startErr: map[string]error{}, startFails: map[string]int{}, afterStop: map[string]moduleRun{}}
}

var (
	runOK      = moduleRun{Result: moduleResult{Kind: "ok"}, Found: true, Seen: true, Ended: true}
	runBusy    = moduleRun{Result: moduleResult{Kind: "refused", Code: "busy"}, Found: true, Seen: true, Ended: true}
	runNoLock  = moduleRun{Ended: true}
	runCut     = moduleRun{Seen: true, Ended: true}
	runForever = moduleRun{Seen: true}
)

func refusedRun(code string) moduleRun {
	return moduleRun{Result: moduleResult{Kind: "refused", Code: code}, Found: true, Seen: true, Ended: true}
}

func failedRun(step, code, undo string) moduleRun {
	return moduleRun{Result: moduleResult{Kind: "failed", Step: step, Code: code, Undo: undo}, Found: true, Seen: true, Ended: true}
}

func (f *fakeAssistant) Start(verb, name, nonce string) error {
	key := verb + " " + name
	f.starts = append(f.starts, key)
	if err := f.startErr[key]; err != nil {
		return err
	}
	if f.startFails[key] > 0 {
		f.startFails[key]--

		return errors.New("the unit is already there")
	}
	run := runOK
	if next := f.script[key]; len(next) > 0 {
		run, f.script[key] = next[0], next[1:]
	}
	f.byNonce[nonce], f.nameOf[nonce] = run, name
	if f.onStart != nil {
		f.onStart(verb, name)
	}

	return nil
}

func (f *fakeAssistant) Look(_, nonce string) moduleRun { return f.byNonce[nonce] }

func (f *fakeAssistant) Stop(name string) error {
	f.stops = append(f.stops, name)
	for nonce, of := range f.nameOf {
		if of == name && !f.byNonce[nonce].Ended {
			run := f.afterStop[name]
			run.Ended, run.Seen = true, true
			f.byNonce[nonce] = run
		}
	}

	return nil
}

func (f *fakeAssistant) Unit(name string) string { return f.units[name] }

// modulesFixture is a rebuild whose box backup names these modules, with the waits of the
// module step cut to nothing.
func modulesFixture(t *testing.T, names ...string) (*rebuildFixture, *fakeAssistant) {
	t.Helper()
	f := newRebuildFixture(t)
	moduleDirsOnly(t)
	a := newFakeAssistant()
	f.modules, f.Rebuilder.Modules = names, a
	wait, tries, limit, poll, stop := moduleBusyWait, moduleBusyTries, moduleLimit, modulePoll, moduleStopWait
	moduleBusyWait, moduleLimit, modulePoll, moduleStopWait = time.Millisecond, 50*time.Millisecond, time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { moduleBusyWait, moduleBusyTries, moduleLimit, modulePoll, moduleStopWait = wait, tries, limit, poll, stop })

	return f, a
}

func moduleStates(f *rebuildFixture) map[string]string {
	states := map[string]string{}
	for _, m := range f.job().Modules {
		states[m.Name] = m.State
	}

	return states
}

func moduleOf(f *rebuildFixture, name string) RebuildModule {
	for _, m := range f.job().Modules {
		if m.Name == name {
			return m
		}
	}

	return RebuildModule{}
}

func TestRebuildInstallsTheModulesOfTheBackup(t *testing.T) {
	f, a := modulesFixture(t, "virt", "mcp")
	require.NoError(t, f.start())

	assert.Equal(t, []string{"install mcp", "install virt"}, a.starts)
	assert.Equal(t, map[string]string{"mcp": RebuildModuleInstalled, "virt": RebuildModuleInstalled}, moduleStates(f))
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
	assert.Equal(t, "", moduleOf(f, "mcp").Nonce, "a run that ended keeps no nonce")
	// after the apps
	assert.Equal(t, "box box", f.log[0])
	assert.Len(t, f.log, 3, "the film app is left out: its disk is not mounted")
}

func TestACloneInstallsTheModulesToo(t *testing.T) {
	f, a := modulesFixture(t, "mcp")
	require.NoError(t, f.Start(context.Background(), RebuildRequest{Destination: "nas", BoxStamp: "box", Mode: RebuildModeClone, Apps: []RebuildApp{{Name: "wiki", Stamp: "2026-11-10"}}}))

	assert.Equal(t, []string{"install mcp"}, a.starts)
	assert.Equal(t, RebuildModuleInstalled, moduleStates(f)["mcp"])
}

func TestAModuleAlreadyHereIsOnlyRestarted(t *testing.T) {
	for _, active := range []bool{true, false} {
		f, a := modulesFixture(t, "mcp")
		writeFiches(t, map[string]string{"mcp.json": `{}`})
		a.units["mcp"] = "casaos-mcp.service"
		f.units.active = active
		require.NoError(t, f.start())

		assert.Empty(t, a.starts)
		assert.Equal(t, RebuildModulePresent, moduleStates(f)["mcp"])
		assert.Equal(t, active, slices.Contains(f.units.restarted, "casaos-mcp.service"), "active=%v restarted=%v", active, f.units.restarted)
	}
}

func TestARefusedModuleDoesNotFailTheRebuild(t *testing.T) {
	f, a := modulesFixture(t, "mcp", "virt")
	a.script["install mcp"] = []moduleRun{refusedRun("catalogue")}
	require.NoError(t, f.start())

	assert.Equal(t, RebuildModuleRefused, moduleStates(f)["mcp"])
	assert.Equal(t, "catalogue", moduleOf(f, "mcp").Code)
	assert.Equal(t, RebuildModuleInstalled, moduleStates(f)["virt"])
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
	assert.Equal(t, "", f.job().Error)
}

func TestAFailedModuleIsCleanedOnceWhenNotUndone(t *testing.T) {
	f, a := modulesFixture(t, "virt")
	a.script["install virt"] = []moduleRun{failedRun("packages", "packages_failed", "rollback_incomplete")}
	require.NoError(t, f.start())
	assert.Equal(t, []string{"install virt", "remove virt"}, a.starts)
	assert.Equal(t, RebuildModule{Name: "virt", State: RebuildModuleFailed, Step: "packages", Code: "packages_failed"}, moduleOf(f, "virt"))

	f, a = modulesFixture(t, "virt")
	a.script["install virt"] = []moduleRun{failedRun("download", "checksum_mismatch", "rolled_back")}
	require.NoError(t, f.start())
	assert.Equal(t, []string{"install virt"}, a.starts)

	f, a = modulesFixture(t, "virt")
	a.script["install virt"] = []moduleRun{failedRun("packages", "packages_failed", "rollback_incomplete")}
	a.script["remove virt"] = []moduleRun{refusedRun("busy")}
	require.NoError(t, f.start())
	assert.Equal(t, "packages_failed; not cleaned", moduleOf(f, "virt").Code)
}

func TestABusyBoxIsTriedAgain(t *testing.T) {
	f, a := modulesFixture(t, "virt")
	a.script["install virt"] = []moduleRun{runBusy, runBusy, runOK}
	require.NoError(t, f.start())
	assert.Equal(t, []string{"install virt", "install virt", "install virt"}, a.starts)
	assert.Equal(t, RebuildModuleInstalled, moduleStates(f)["virt"])

	f, a = modulesFixture(t, "virt")
	for range 12 {
		a.script["install virt"] = append(a.script["install virt"], runBusy)
	}
	require.NoError(t, f.start())
	assert.Len(t, a.starts, 10)
	assert.Equal(t, RebuildModule{Name: "virt", State: RebuildModuleRefused, Code: "busy"}, moduleOf(f, "virt"))
}

func TestARunThatNeverHadTheLockIsBusy(t *testing.T) {
	f, a := modulesFixture(t, "virt")
	a.script["install virt"] = []moduleRun{runNoLock, runOK}
	require.NoError(t, f.start())

	assert.Equal(t, []string{"install virt", "install virt"}, a.starts)
	assert.Equal(t, RebuildModuleInstalled, moduleStates(f)["virt"])
}

func TestARunWithoutResultIsCut(t *testing.T) {
	f, a := modulesFixture(t, "virt")
	a.script["install virt"] = []moduleRun{runCut}
	require.NoError(t, f.start())
	assert.Equal(t, RebuildModuleCut, moduleStates(f)["virt"])
	assert.Equal(t, []string{"install virt", "remove virt"}, a.starts)

	// with its fiche, the module is installed: its log may be another run's by now
	f, a = modulesFixture(t, "virt")
	a.script["install virt"] = []moduleRun{runCut}
	a.onStart = func(string, string) { writeFiches(t, map[string]string{"virt.json": `{}`}) }
	require.NoError(t, f.start())
	assert.Equal(t, RebuildModuleInstalled, moduleStates(f)["virt"])
	assert.Equal(t, []string{"install virt"}, a.starts, "a module that has its fiche is never removed")
}

func TestAModuleThatCannotBeStartedIsSaid(t *testing.T) {
	f, a := modulesFixture(t, "mcp", "virt")
	a.startErr["install mcp"] = assert.AnError
	require.NoError(t, f.start())

	assert.Equal(t, RebuildModule{Name: "mcp", State: RebuildModuleFailed, Code: "start_failed"}, moduleOf(f, "mcp"))
	assert.Equal(t, RebuildModuleInstalled, moduleStates(f)["virt"])
}

func TestAModuleOverTheLimitIsStopped(t *testing.T) {
	f, a := modulesFixture(t, "virt")
	a.script["install virt"] = []moduleRun{runForever}
	require.NoError(t, f.start())
	assert.Equal(t, []string{"virt"}, a.stops)
	assert.Equal(t, RebuildModule{Name: "virt", State: RebuildModuleFailed, Code: "timeout"}, moduleOf(f, "virt"))

	f, a = modulesFixture(t, "virt")
	a.script["install virt"] = []moduleRun{runForever}
	a.afterStop["virt"] = failedRun("packages", "interrupted", "rolled_back")
	require.NoError(t, f.start())
	assert.Equal(t, RebuildModule{Name: "virt", State: RebuildModuleFailed, Step: "packages", Code: "interrupted"}, moduleOf(f, "virt"))
	assert.Equal(t, []string{"install virt"}, a.starts, "what was undone needs no cleaning")
}

func TestStopDuringAModuleStopsItAndSkipsTheRest(t *testing.T) {
	f, a := modulesFixture(t, "mcp", "virt")
	a.script["install mcp"] = []moduleRun{runForever}
	a.afterStop["mcp"] = failedRun("packages", "interrupted", "rolled_back")
	a.onStart = func(string, string) { require.NoError(t, AbortRebuild()) }
	require.NoError(t, f.start())

	assert.Equal(t, []string{"mcp"}, a.stops)
	assert.Equal(t, []string{"install mcp"}, a.starts)
	assert.Equal(t, RebuildModuleFailed, moduleStates(f)["mcp"])
	assert.Equal(t, "interrupted", moduleOf(f, "mcp").Code)
	assert.Equal(t, RebuildModuleSkipped, moduleStates(f)["virt"])
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
}

func TestStopBeforeTheModulesSkipsThemAll(t *testing.T) {
	f, a := modulesFixture(t, "mcp", "virt")
	f.onApp = func(string) { _ = AbortRebuild() }
	require.NoError(t, f.start())

	assert.Empty(t, a.starts)
	assert.Equal(t, map[string]string{"mcp": RebuildModuleSkipped, "virt": RebuildModuleSkipped}, moduleStates(f))
}

func TestAResumedRebuildWaitsForTheRunUnderWay(t *testing.T) {
	f, a := modulesFixture(t)
	writeFiches(t, map[string]string{"mcp.json": `{}`})
	require.NoError(t, saveRebuild(&Rebuild{Destination: "nas", BoxStamp: "box", BoxDone: true, Phase: RebuildPhaseInterrupted, Apps: []RebuildApp{}, Modules: []RebuildModule{
		{Name: "mcp", State: RebuildModuleInstalled},
		{Name: "virt", State: RebuildModuleRunning, Nonce: aNonce},
	}}))
	a.byNonce[aNonce] = runOK
	require.NoError(t, f.Resume())

	assert.Empty(t, a.starts, "the run under way is the one awaited")
	assert.Equal(t, map[string]string{"mcp": RebuildModuleInstalled, "virt": RebuildModuleInstalled}, moduleStates(f))
}

func TestResumeTriesAgainTheModulesThatDidNotComeBack(t *testing.T) {
	f, a := modulesFixture(t)
	writeFiches(t, map[string]string{"e.json": `{}`, "f.json": `{}`})
	require.NoError(t, saveRebuild(&Rebuild{Destination: "nas", BoxStamp: "box", BoxDone: true, Phase: RebuildPhaseReport, Apps: []RebuildApp{}, Modules: []RebuildModule{
		{Name: "a", State: RebuildModuleRefused, Code: "busy"},
		{Name: "b", State: RebuildModuleFailed, Step: "packages", Code: "packages_failed"},
		{Name: "c", State: RebuildModuleCut},
		{Name: "d", State: RebuildModuleSkipped},
		{Name: "e", State: RebuildModuleInstalled},
		{Name: "f", State: RebuildModulePresent},
	}}))
	require.NoError(t, f.Resume())

	assert.Equal(t, []string{"install a", "install b", "install c", "install d"}, a.starts)
	assert.Equal(t, RebuildModule{Name: "b", State: RebuildModuleInstalled}, moduleOf(f, "b"))
	assert.Equal(t, RebuildModuleInstalled, moduleStates(f)["e"])
	assert.Equal(t, RebuildModulePresent, moduleStates(f)["f"])
}

func TestTheNamesOfTheBoxRestoreEnterTheJob(t *testing.T) {
	was := []RebuildModule{{Name: "mcp", State: RebuildModuleInstalled}, {Name: "old", State: RebuildModuleFailed, Code: "x"}}
	got := mergeModules(was, []string{"virt", "mcp", "../x", "mcp"})
	assert.Equal(t, []RebuildModule{{Name: "mcp", State: RebuildModuleInstalled}, {Name: "old", State: RebuildModuleFailed, Code: "x"}, {Name: "virt", State: RebuildModuleTodo}}, got)
}

// The unit of a module is the core's too: a run that is not the rebuild's is never stopped.
func TestAJobOfTheModuleThatIsNotOursIsNotStopped(t *testing.T) {
	f, a := modulesFixture(t, "virt")
	a.script["install virt"] = []moduleRun{{}}
	require.NoError(t, f.start())

	assert.Empty(t, a.stops)
	assert.Equal(t, RebuildModule{Name: "virt", State: RebuildModuleFailed, Code: "timeout"}, moduleOf(f, "virt"))
	assert.Equal(t, []string{"install virt"}, a.starts, "nothing of ours to clean")
}

func TestAStartThatFailsIsTriedAgain(t *testing.T) {
	f, a := modulesFixture(t, "virt")
	a.startFails["install virt"] = 2
	require.NoError(t, f.start())

	assert.Len(t, a.starts, 3)
	assert.Equal(t, RebuildModuleInstalled, moduleStates(f)["virt"])
}

func TestAModuleInstalledMeanwhileIsNotAskedForAgain(t *testing.T) {
	f, a := modulesFixture(t, "virt")
	a.script["install virt"] = []moduleRun{runBusy}
	a.onStart = func(string, string) { writeFiches(t, map[string]string{"virt.json": `{}`}) }
	require.NoError(t, f.start())

	assert.Equal(t, []string{"install virt"}, a.starts)
	assert.Equal(t, RebuildModuleInstalled, moduleStates(f)["virt"])
}

func TestStopWhileTheBoxIsBusySkipsTheModule(t *testing.T) {
	f, a := modulesFixture(t, "mcp", "virt")
	a.script["install mcp"] = []moduleRun{runBusy}
	a.onStart = func(string, string) { require.NoError(t, AbortRebuild()) }
	require.NoError(t, f.start())

	assert.Equal(t, []string{"install mcp"}, a.starts)
	assert.Equal(t, map[string]string{"mcp": RebuildModuleSkipped, "virt": RebuildModuleSkipped}, moduleStates(f))
}
