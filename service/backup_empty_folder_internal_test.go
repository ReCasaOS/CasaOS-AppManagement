package service

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/restic"
)

// A folder that held no file when it was copied has nothing at a destination kept
// as copies, and the manifest says so (BackupOperation.Empty). The whole restores
// make such a folder. These are the other readers of a backup's parts: looking
// inside it, taking some of it back, and verifying it.
//
// All three ask the engine first. Told the destination holds nothing there, they
// take a folder the manifest marks for the empty folder it was. An engine that
// kept the folder answers for itself, and a folder the manifest does not mark is
// a part the copy lost.

// withItsBindFolderEmpty rewrites the demo backup as one whose bind folder held no
// file, and gives that folder's path in the backup.
func withItsBindFolderEmpty(t *testing.T, browser *browsableRestorer, manifest BackupManifest) string {
	t.Helper()

	empty := ""
	for i, operation := range manifest.Operations {
		if operation.Kind == BackupKindBind && operation.Directory {
			manifest.Operations[i].Empty = true
			empty = operation.Destination
		}
	}
	if empty == "" {
		t.Fatal("the demo app has a bind folder")
	}
	raw, err := stdjson.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	browser.files[path.Join(RootFor("demo", restoreStamp), ManifestFileName)] = raw

	return empty
}

// inTheDemoBackup is where a path of the demo backup sits at the destination.
func inTheDemoBackup(rel string) string {
	return path.Join(RootFor("demo", restoreStamp), rel)
}

func TestAFolderThatHeldNoFileOpensEmpty(t *testing.T) {
	browser, _, _, manifest := browsableBackup(t)
	empty := withItsBindFolderEmpty(t, browser, manifest)
	browser.absent = inTheDemoBackup(empty)

	files, err := BrowseBackup(context.Background(), browser, "offsite", "demo", restoreStamp, empty)
	if err != nil {
		t.Fatalf("the destination holds nothing of it, as the manifest says: %v", err)
	}
	if len(files) != 0 {
		t.Fatalf("an empty folder holds nothing: %v", names(files))
	}
}

func TestAFolderMarkedEmptyOpensOnWhatTheEngineKeptOfIt(t *testing.T) {
	browser, _, _, manifest := browsableBackup(t)
	empty := withItsBindFolderEmpty(t, browser, manifest)
	browser.content[inTheDemoBackup(empty)] = []rclone.File{{Name: "sub", Directory: true}}

	files, err := BrowseBackup(context.Background(), browser, "offsite", "demo", restoreStamp, empty)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"sub"}; !reflect.DeepEqual(names(files), want) {
		t.Fatalf("got %v, want %v", names(files), want)
	}
}

func TestAFolderTheCopyLostDoesNotOpenAsAnEmptyOne(t *testing.T) {
	browser, _, _, manifest := browsableBackup(t)
	lost := operationOf(t, manifest, BackupKindBind).Destination
	browser.absent = inTheDemoBackup(lost)

	if _, err := BrowseBackup(context.Background(), browser, "offsite", "demo", restoreStamp, lost); err == nil {
		t.Fatal("a part the copy lost is an error, not an empty folder")
	}
}

// takeBack takes one path of the demo backup back onto the app.
func takeBack(t *testing.T, browser *browsableRestorer, app *ComposeApp, rel string) (RestoreReport, error) {
	t.Helper()

	return RestoreBackup(context.Background(), app, &fakeBackupDocker{mountpoints: demoMountpoints()}, browser, noInstall, RestoreOptions{
		Destination: "offsite", App: "demo", Stamp: restoreStamp, Containers: running("c1"),
		Paths: []string{rel},
	})
}

// Taken back, the folder is made, as the whole restore makes it.
func TestAFolderThatHeldNoFileIsTakenBackByMakingIt(t *testing.T) {
	browser, app, dir, manifest := browsableBackup(t)
	made := makeRestoredFolderRecorded(t)
	empty := withItsBindFolderEmpty(t, browser, manifest)
	browser.absent = inTheDemoBackup(empty)

	report, err := takeBack(t, browser, app, empty)
	if err != nil {
		t.Fatal(err)
	}

	if len(*made) != 1 || (*made)[0] != dir+"/config" {
		t.Fatalf("the folder is made, at this box's path, and only it: %v", *made)
	}
	if len(report.Restored) != 1 || len(report.Missing) != 0 {
		t.Fatalf("%+v", report)
	}
}

func TestAFolderMarkedEmptyComesBackFromAnEngineThatKeptIt(t *testing.T) {
	browser, app, dir, manifest := browsableBackup(t)
	made := makeRestoredFolderRecorded(t)
	empty := withItsBindFolderEmpty(t, browser, manifest)

	report, err := takeBack(t, browser, app, empty)
	if err != nil {
		t.Fatal(err)
	}

	if len(browser.taken) != 1 || browser.taken[0].host != dir+"/config" {
		t.Fatalf("the engine brings it back: %+v", browser.taken)
	}
	if len(*made) != 0 || len(report.Restored) != 1 {
		t.Fatalf("nothing is made in place of what the engine holds: %v %+v", *made, report)
	}
}

func TestAFolderTheCopyLostIsNotTakenBackAsAnEmptyOne(t *testing.T) {
	browser, app, _, manifest := browsableBackup(t)
	made := makeRestoredFolderRecorded(t)
	lost := operationOf(t, manifest, BackupKindBind).Destination
	browser.absent = inTheDemoBackup(lost)

	_, err := takeBack(t, browser, app, lost)

	if err == nil || !strings.Contains(err.Error(), lost) {
		t.Fatalf("it fails and says which part: %v", err)
	}
	if len(*made) != 0 {
		t.Fatalf("no folder is made in place of a lost part: %v", *made)
	}
}

// What restic prints when it fails can quote rclone, which carries its
// repository: its failure is never read as "nothing there".
func TestNothingThereIsOnlyRcloneSayingThePathIsNotHeld(t *testing.T) {
	absent := &rclone.NotFoundError{Remote: "demo/stamp/binds/1"}

	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{absent, true},
		{fmt.Errorf("restoring binds/1: %w", absent), true},
		{errors.New("rclone: error in ListJSON: directory not found"), true},
		{errors.New("rclone: AccessDenied"), false},
		{&restic.ExitError{Code: 1, Message: "rclone: Failed to ls: directory not found"}, false},
	} {
		if got := nothingThere(tc.err); got != tc.want {
			t.Errorf("%v: got %v, want %v", tc.err, got, tc.want)
		}
	}
}

// Any other answer of the engine about a folder marked empty is the engine's
// failure: it is not shown as an empty folder, and no folder is made for it.
func TestAFailureOfTheEngineIsNotTakenForAnEmptyFolder(t *testing.T) {
	browser, app, _, manifest := browsableBackup(t)
	made := makeRestoredFolderRecorded(t)
	empty := withItsBindFolderEmpty(t, browser, manifest)
	browser.absent = inTheDemoBackup(empty)
	browser.failure = &restic.ExitError{Code: 1, Message: "rclone: Failed to ls: directory not found"}

	if _, err := BrowseBackup(context.Background(), browser, "offsite", "demo", restoreStamp, empty); !errors.Is(err, browser.failure) {
		t.Fatalf("looking inside says what failed: %v", err)
	}
	if _, err := takeBack(t, browser, app, empty); !errors.Is(err, browser.failure) || len(*made) != 0 {
		t.Fatalf("taking it back says what failed and makes nothing: %v %v", err, *made)
	}
}

// inspectedClient is a destination that holds nothing at one path, and remembers
// which parts the verification asked it about.
type inspectedClient struct {
	*fakeVerificationClient
	inspected []string
	absent    string
}

func (c *inspectedClient) InspectBackupPath(ctx context.Context, destination, remotePath string, directory bool) (rclone.VerificationSize, error) {
	c.inspected = append(c.inspected, remotePath)
	if remotePath == c.absent {
		return rclone.VerificationSize{}, &rclone.NotFoundError{Remote: remotePath}
	}

	return c.fakeVerificationClient.InspectBackupPath(ctx, destination, remotePath, directory)
}

var (
	aFolderWithFiles   = BackupOperation{Kind: BackupKindBind, Source: "/production/never-write-here", Destination: "binds/1", Directory: true}
	aFolderMarkedEmpty = BackupOperation{Kind: BackupKindBind, Source: "/production/cache", Destination: "binds/2", Directory: true, Empty: true}
)

// whereTheSecondFolderIs is the second folder's path at the destination of verificationFixture.
const whereTheSecondFolderIs = "demo/2026-10-04/binds/2"

// verificationOf verifies a demo backup made of these parts, at a destination
// that holds nothing at absent.
func verificationOf(t *testing.T, absent string, operations ...BackupOperation) (BackupVerificationRecord, *inspectedClient) {
	t.Helper()

	m, logPath, opts, fake := verificationFixture(t)
	raw, err := stdjson.Marshal(BackupManifest{FormatVersion: BackupFormatVersion, App: opts.App, Operations: operations, MarksEmpty: true})
	if err != nil {
		t.Fatal(err)
	}
	fake.manifest = raw
	client := &inspectedClient{fakeVerificationClient: fake, absent: absent}

	if _, err := m.start(logPath, opts, client); err != nil {
		t.Fatal(err)
	}

	return awaitVerification(t, m, logPath), client
}

func TestBackupVerificationPassesOverAFolderThatHeldNoFile(t *testing.T) {
	record, client := verificationOf(t, whereTheSecondFolderIs, aFolderWithFiles, aFolderMarkedEmpty)

	if record.Status != "passed" || record.CheckedOperations != 2 || record.Files != 1 {
		t.Fatalf("both parts are checked, and the one that is there is read back: %+v", record)
	}
	if len(client.paths) != 1 {
		t.Fatalf("nothing is retrieved for the folder that held no file: %v", client.paths)
	}
}

// Passed means something was read back and compared: a backup that is nothing but
// such folders gets the verdict of one a verification cannot read, not a pass.
func TestBackupVerificationOfNothingButFoldersThatHeldNoFileIsNotAPass(t *testing.T) {
	record, client := verificationOf(t, whereTheSecondFolderIs, aFolderMarkedEmpty)

	if record.Status != "not_verifiable" || record.Error == "" || record.CheckedOperations != 0 {
		t.Fatalf("nothing was read back, and the record says so: %+v", record)
	}
	if len(client.paths) != 0 {
		t.Fatalf("nothing is retrieved: %v", client.paths)
	}
}

func TestBackupVerificationReadsBackAFolderMarkedEmptyThatIsThere(t *testing.T) {
	record, client := verificationOf(t, "", aFolderWithFiles, aFolderMarkedEmpty)

	if record.Status != "passed" || record.CheckedOperations != 2 || len(client.paths) != 2 {
		t.Fatalf("what the destination holds is read back, whatever the mark says: %+v %v", record, client.paths)
	}
}

func TestBackupVerificationStillFailsOnAPartTheCopyLost(t *testing.T) {
	lost := aFolderMarkedEmpty
	lost.Empty = false

	record, client := verificationOf(t, whereTheSecondFolderIs, aFolderWithFiles, lost)

	if record.Status != "failed" || !strings.Contains(record.Error, "could not be inspected") {
		t.Fatalf("a part the manifest does not mark and the destination does not hold fails the verification: %+v", record)
	}
	if len(client.paths) != 0 {
		t.Fatalf("nothing is retrieved once a part is known lost: %v", client.paths)
	}
}
