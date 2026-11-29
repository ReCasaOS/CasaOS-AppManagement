package service

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"
)

// openRebuild leaves a rebuild open for the test, and returns what closes it.
func openRebuild(t *testing.T) (closeIt func()) {
	t.Helper()
	useRebuildFile(t)
	if err := saveRebuild(&Rebuild{Destination: "nas", Phase: RebuildPhaseReport}); err != nil {
		t.Fatal(err)
	}

	return func() {
		if err := removeRebuild(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAnUnreadableRebuildHoldsToo(t *testing.T) {
	file := useRebuildFile(t)
	if rebuildHolds() {
		t.Fatal("held without a rebuild")
	}
	if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !rebuildHolds() {
		t.Fatal("not held with a rebuild nobody can read")
	}
}

func TestScheduledBackupsWaitWhileARebuildIsOpen(t *testing.T) {
	schedulerInTempDir(t)
	closeIt := openRebuild(t)
	if err := SaveBackupSchedules([]BackupSchedule{daily(time.Time{})}); err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{}
	RunDueBackups(context.Background(), at(10, 7, 0), runner)
	schedules, err := BackupSchedules()
	if err != nil || len(runner.ran) != 0 || !schedules[0].LastRun.IsZero() {
		t.Fatalf("ran %v, schedules %+v, %v", runner.ran, schedules, err)
	}

	closeIt()
	RunDueBackups(context.Background(), at(10, 7, 1), runner)
	if len(runner.ran) != 1 {
		t.Fatalf("after the close: %v", runner.ran)
	}
}

func TestForcedBackupsAreRefusedWhileARebuildIsOpen(t *testing.T) {
	schedulerInTempDir(t)
	openRebuild(t)
	if err := SaveBackupSchedules([]BackupSchedule{daily(time.Time{})}); err != nil {
		t.Fatal(err)
	}

	runner := &fakeRunner{}
	result, err := ForceSchedules(context.Background(), ForceRequest{}, runner)
	forcedRuns.Wait()
	if !errors.Is(err, ErrRebuildOpen) || len(result.Started) != 0 || len(result.Refused) != 1 || len(runner.ran) != 0 {
		t.Fatalf("%+v %v, ran %v", result, err, runner.ran)
	}
}

func TestSyncsWaitAndCannotBeStartedWhileARebuildIsOpen(t *testing.T) {
	passes, _ := syncTickIn(t, false, dueTask("1", "photos"))
	closeIt := openRebuild(t)

	RunDueSyncs(context.Background(), at(10, 7, 0), nil)
	syncPasses.Wait()
	tasks, err := SyncTasks()
	if err != nil || len(passes.names()) != 0 || !tasks[0].LastRun.IsZero() {
		t.Fatalf("ran %v, %+v, %v", passes.names(), tasks, err)
	}
	for _, mode := range []syncMode{syncNormal, syncFirstPass} {
		if err := StartSync("1", mode, nil); !errors.Is(err, ErrRebuildOpen) {
			t.Fatalf("started by hand: %v", err)
		}
	}

	closeIt()
	RunDueSyncs(context.Background(), at(10, 7, 1), nil)
	syncPasses.Wait()
	if len(passes.names()) != 1 {
		t.Fatalf("after the close: %v", passes.names())
	}
}

func TestResticChecksWaitWhileARebuildIsOpen(t *testing.T) {
	checksInTempDir(t)
	closeIt := openRebuild(t)
	checker := &fakeChecker{destinations: []string{"nas"}, kept: map[string]bool{"nas": true}}

	RunDueResticChecks(context.Background(), checkDay, checker)
	if checks, err := ResticChecks(); err != nil || len(checks) != 0 {
		t.Fatalf("checked: %v %v", checks, err)
	}

	closeIt()
	RunDueResticChecks(context.Background(), checkDay, checker)
	if checks, err := ResticChecks(); err != nil || len(checks) != 1 {
		t.Fatalf("after the close: %v %v", checks, err)
	}
}

func TestVerificationsWaitWhileARebuildIsOpen(t *testing.T) {
	verificationTourInTempDir(t)
	closeIt := openRebuild(t)
	saveVerificationSchedule(t, VerificationSchedule{Enabled: true, EveryDays: 7, At: "03:00", LastRun: paris(1, 3, 0)})
	_ = SaveBackupSchedules([]BackupSchedule{{App: "immich", Destination: "nas", Every: ScheduleDaily, At: "03:00", Enabled: true}})
	recordRuns(t, BackupRunRecord{App: "immich", Destination: "nas", Stamp: "s1", StartedAt: paris(7, 3, 0)})
	clockAt(t, paris(8, 3, 5))

	client := &tourClient{}
	RunDueVerifications(context.Background(), paris(8, 3, 0), client)
	if got := client.seen(); len(got) != 0 {
		t.Fatalf("verified: %v", got)
	}

	closeIt()
	RunDueVerifications(context.Background(), paris(8, 3, 1), client)
	if got := client.seen(); !slices.Equal(got, []string{"immich/s1"}) {
		t.Fatalf("after the close: %v", got)
	}
}

func TestAutomaticUpdatesWaitWhileARebuildIsOpen(t *testing.T) {
	updated := nightBox(t, nil)
	closeIt := openRebuild(t)
	if _, err := SetAppAutoUpdate("immich", true, afternoon); err != nil {
		t.Fatal(err)
	}

	RunDueAutoUpdates(context.Background(), tonight.Add(10*time.Minute))
	if len(*updated) != 0 {
		t.Fatalf("updated: %v", *updated)
	}

	closeIt()
	RunDueAutoUpdates(context.Background(), tonight.Add(20*time.Minute))
	if len(*updated) != 1 {
		t.Fatalf("after the close: %v", *updated)
	}
}

func TestTheWeeklyCleanupWaitsWhileARebuildIsOpen(t *testing.T) {
	daemon := weeklyBox(t)
	closeIt := openRebuild(t)
	if _, err := SetCleanupWeekly(true, wednesday); err != nil {
		t.Fatal(err)
	}

	RunDueCleanup(context.Background(), nextSunday.Add(time.Hour))
	state, err := readCleanupState()
	if err != nil || state.LastSlot.Equal(nextSunday) {
		t.Fatalf("ran: %+v %v %+v", state, err, daemon)
	}
	if reason := cleanupHeld(); reason != CleanupHeldBusy {
		t.Fatalf("a click is not held: %q", reason)
	}
	if _, err := beginCleanup(); err == nil {
		t.Fatal("a cleanup began")
	}

	closeIt()
	RunDueCleanup(context.Background(), nextSunday.Add(2*time.Hour))
	if state, err := readCleanupState(); err != nil || !state.LastSlot.Equal(nextSunday) {
		t.Fatalf("after the close: %+v %v", state, err)
	}
}

func TestGitWorkWaitsWhileARebuildIsOpen(t *testing.T) {
	upgradeFlagIn(t)
	closeIt := openRebuild(t)
	if !heldForUpgrade("a check") {
		t.Fatal("git work is not held")
	}
	closeIt()
	if heldForUpgrade("a check") {
		t.Fatal("git work is still held")
	}
}

func TestTheOperationsListShowsTheRebuild(t *testing.T) {
	closeIt := openRebuild(t)
	want := AppOperation{App: SystemBackupName, Kind: "rebuild"}
	if got := RunningOperations(); !slices.Contains(got, want) {
		t.Fatalf("operations: %+v", got)
	}
	closeIt()
	if got := RunningOperations(); slices.Contains(got, want) {
		t.Fatalf("operations: %+v", got)
	}
}
