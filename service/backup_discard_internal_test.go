package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
)

// purgingCopier is a destination that can also delete a run, as the router can.
type purgingCopier struct {
	*fakeCopier
	purged   []string
	purgeErr error
	// runs are the stamps the destination holds per app; runsErr is its answer instead
	runs    map[string][]string
	runsErr error
}

func (p *purgingCopier) Runs(_, app string) ([]string, error) { return p.runs[app], p.runsErr }

func (p *purgingCopier) Purge(_ context.Context, _, remotePath string) error {
	p.purged = append(p.purged, remotePath)

	return p.purgeErr
}

// A run that failed half way left part of itself at the destination, which every list of
// runs then offers as a backup: what it wrote is deleted.
func TestAFailedRunIsRemovedFromTheDestination(t *testing.T) {
	app, dir := appWithOneBindAndOneVolume(t)
	docker := &fakeBackupDocker{mountpoints: map[string]string{"demo_data": "/x"}}
	copier := &purgingCopier{fakeCopier: &fakeCopier{failOn: dir + "/config"}}

	_, err := RunBackup(context.Background(), app, docker, copier, BackupOptions{Destination: "offsite", Stamp: "run"})
	if err == nil {
		t.Fatal("want the failure")
	}
	if !slices.Equal(copier.purged, []string{RootFor("demo", "run")}) {
		t.Fatalf("purged %v", copier.purged)
	}
}

// A refusal that came before anything was copied deletes nothing: the stamp may be another
// run's.
func TestARunRefusedBeforeAnyCopyRemovesNothing(t *testing.T) {
	app, _ := appWithOneBindAndOneVolume(t)
	docker := &fakeBackupDocker{mountpoints: map[string]string{"demo_data": "/x"}}
	copier := &purgingCopier{fakeCopier: &fakeCopier{}}

	_, err := RunBackup(context.Background(), app, docker, copier, BackupOptions{
		Destination: "offsite", Stamp: "run", HoldStill: true,
		Containers: func(context.Context) (map[string][]codegen.ContainerSummary, error) {
			return nil, errors.New("docker is not answering")
		},
	})
	if err == nil {
		t.Fatal("want the refusal")
	}
	if len(copier.calls) != 0 || len(copier.purged) != 0 {
		t.Fatalf("copied %v, purged %v", copier.calls, copier.purged)
	}
}

func TestARunThatWorkedIsKept(t *testing.T) {
	app, _ := appWithOneBindAndOneVolume(t)
	docker := &fakeBackupDocker{mountpoints: map[string]string{"demo_data": "/x"}}
	copier := &purgingCopier{fakeCopier: &fakeCopier{}}

	if _, err := RunBackup(context.Background(), app, docker, copier, BackupOptions{Destination: "offsite", Stamp: "run"}); err != nil {
		t.Fatal(err)
	}
	if len(copier.purged) != 0 {
		t.Fatalf("purged %v", copier.purged)
	}
}

// The run's own failure is what is said, not the clean-up's.
func TestACleanUpThatFailsDoesNotHideWhyTheRunFailed(t *testing.T) {
	app, dir := appWithOneBindAndOneVolume(t)
	docker := &fakeBackupDocker{mountpoints: map[string]string{"demo_data": "/x"}}
	copier := &purgingCopier{fakeCopier: &fakeCopier{failOn: dir + "/config"}, purgeErr: errors.New("destination offline")}

	_, err := RunBackup(context.Background(), app, docker, copier, BackupOptions{Destination: "offsite", Stamp: "run"})
	if err == nil || err.Error() == "destination offline" || !strings.Contains(err.Error(), "config") {
		t.Fatalf("got %v", err)
	}
}

func TestAFailedBackupOfTheBoxIsRemovedFromTheDestination(t *testing.T) {
	logInTempDir(t)
	copier := &purgingCopier{fakeCopier: &fakeCopier{failAll: true}}

	_, err := RunSystemBackup(context.Background(), copier, &fakeUnits{}, SystemBackupOptions{Destination: "offsite", Stamp: restoreStamp})
	if err == nil {
		t.Fatal("want the failure")
	}
	if !slices.Equal(copier.purged, []string{RootFor(SystemBackupName, restoreStamp)}) {
		t.Fatalf("purged %v", copier.purged)
	}

	// services that will not stop: nothing was copied, nothing is deleted
	copier = &purgingCopier{fakeCopier: &fakeCopier{}}
	_, err = RunSystemBackup(context.Background(), copier, &fakeUnits{failStop: "casaos"}, SystemBackupOptions{
		Destination: "offsite", Stamp: restoreStamp, HoldStill: true,
	})
	if err == nil || len(copier.purged) != 0 {
		t.Fatalf("%v, purged %v", err, copier.purged)
	}
}

// Two runs given the same stamp (a click and a tick in the same second): the one that
// finds the folder there already deletes nothing when it fails.
func TestAFailedRunNeverDeletesAFolderThatWasThereBefore(t *testing.T) {
	app, dir := appWithOneBindAndOneVolume(t)
	docker := &fakeBackupDocker{mountpoints: map[string]string{"demo_data": "/x"}}

	for _, copier := range []*purgingCopier{
		{fakeCopier: &fakeCopier{failOn: dir + "/config"}, runs: map[string][]string{"demo": {"s"}}},
		// the destination cannot say: it may be there
		{fakeCopier: &fakeCopier{failOn: dir + "/config"}, runsErr: errors.New("timeout")},
	} {
		if _, err := RunBackup(context.Background(), app, docker, copier, BackupOptions{Destination: "offsite", Stamp: "s"}); err == nil {
			t.Fatal("want the failure")
		}
		if len(copier.purged) != 0 {
			t.Fatalf("purged %v", copier.purged)
		}
	}

	// an app with no folder there yet: what the run made is deleted
	copier := &purgingCopier{fakeCopier: &fakeCopier{failOn: dir + "/config"}, runsErr: errors.New("directory not found")}
	if _, err := RunBackup(context.Background(), app, docker, copier, BackupOptions{Destination: "offsite", Stamp: "s"}); err == nil {
		t.Fatal("want the failure")
	}
	if !slices.Equal(copier.purged, []string{RootFor("demo", "s")}) {
		t.Fatalf("purged %v", copier.purged)
	}
}

func TestOneRunAtATimeUnderAStamp(t *testing.T) {
	app, _ := appWithOneBindAndOneVolume(t)
	docker := &fakeBackupDocker{mountpoints: map[string]string{"demo_data": "/x"}}
	release, err := claimStamp("demo", "offsite", "s")
	if err != nil {
		t.Fatal(err)
	}

	copier := &purgingCopier{fakeCopier: &fakeCopier{}}
	_, err = RunBackup(context.Background(), app, docker, copier, BackupOptions{Destination: "offsite", Stamp: "s"})
	if !errors.Is(err, ErrStampInUse) || len(copier.calls) != 0 {
		t.Fatalf("%v, copied %v", err, copier.calls)
	}
	// another destination, or the same once the first has ended, is fine
	if _, err := RunBackup(context.Background(), app, docker, copier, BackupOptions{Destination: "usb", Stamp: "s"}); err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := RunBackup(context.Background(), app, docker, copier, BackupOptions{Destination: "offsite", Stamp: "s"}); err != nil {
		t.Fatal(err)
	}
}
