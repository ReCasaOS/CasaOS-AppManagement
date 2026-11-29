package service

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"path"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
)

// A backup taken before folders with no file were marked (BackupOperation.Empty)
// says nothing of them, and a stamped copy keeps nothing of such a folder. Its
// readers say the part is missing and go on, instead of failing on it. A backup
// that marks them (BackupManifest.MarksEmpty) still fails on a part it lost.

// absentRestorer is a destination that holds nothing at one path, and says so in
// rclone's words.
type absentRestorer struct {
	*fakeRestorer
	absent string
	// there: the folder is at the destination after all, and the failure came from
	// somewhere under it, or from a destination that went away and came back
	there bool
}

func (a *absentRestorer) List(_ context.Context, _, remotePath, _ string) ([]rclone.File, error) {
	if remotePath == a.absent && !a.there {
		return nil, errors.New("rclone: error in ListJSON: directory not found")
	}

	return nil, nil
}

func (a *absentRestorer) RestoreDirectory(ctx context.Context, destination, remotePath, hostPath string) error {
	if remotePath == a.absent {
		return errors.New("rclone: directory not found")
	}

	return a.fakeRestorer.RestoreDirectory(ctx, destination, remotePath, hostPath)
}

// asBeforeTheMarks rewrites a manifest as an older version wrote it.
func asBeforeTheMarks(t *testing.T, files map[string][]byte, root string, manifest BackupManifest) {
	t.Helper()
	manifest.MarksEmpty = false
	for i := range manifest.Operations {
		manifest.Operations[i].Empty = false
	}
	raw, err := stdjson.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	files[path.Join(root, ManifestFileName)] = raw
}

func TestABoxRestoreOfAnOldBackupSaysAnAbsentFolderIsMissingAndGoesOn(t *testing.T) {
	logInTempDir(t)
	atTheDefaultDataRoot(t)
	made := makeRestoredFolderRecorded(t)

	var manifest BackupManifest
	if err := stdjson.Unmarshal(manifestOf("/var/lib/casaos/1", "/var/lib/casaos/fleet"), &manifest); err != nil {
		t.Fatal(err)
	}
	root := RootFor(SystemBackupName, restoreStamp)
	files := map[string][]byte{}
	asBeforeTheMarks(t, files, root, manifest)
	restorer := &absentRestorer{fakeRestorer: &fakeRestorer{files: files}, absent: path.Join(root, "binds/1")}

	report, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, SystemRestoreOptions{Destination: "offsite", Stamp: restoreStamp})
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Missing) != 1 || report.Missing[0].Target != "/var/lib/casaos/1" || len(report.Restored) != 1 {
		t.Fatalf("the absent folder is said missing and the other comes back: %+v", report)
	}
	if len(*made) != 1 || (*made)[0] != "/var/lib/casaos/1" {
		t.Fatalf("the folder is there for what needs it: %v", *made)
	}
}

func TestAnAppRestoreOfAnOldBackupSaysAnAbsentFolderIsMissingAndGoesOn(t *testing.T) {
	logInTempDir(t)
	made := makeRestoredFolderRecorded(t)
	app, dir := appWithOneBindAndOneVolume(t)
	restorer, manifest := backupOf(t, app)
	root := RootFor("demo", restoreStamp)
	asBeforeTheMarks(t, restorer.files, root, manifest)
	absent := &absentRestorer{fakeRestorer: restorer, absent: path.Join(root, operationOf(t, manifest, BackupKindBind).Destination)}

	report, err := RestoreBackup(context.Background(), app, &fakeBackupDocker{mountpoints: demoMountpoints()}, absent, noInstall, RestoreOptions{
		Destination: "offsite", App: "demo", Stamp: restoreStamp, Containers: running("c1"),
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(report.Missing) != 1 || len(report.Restored) != 1 || len(*made) != 1 || (*made)[0] != dir+"/config" {
		t.Fatalf("the absent folder is said missing and the rest comes back: %+v %v", report, *made)
	}
}

func TestAnOldBackupOpensAndGivesBackAnAbsentFolderAsMissing(t *testing.T) {
	browser, app, dir, manifest := browsableBackup(t)
	made := makeRestoredFolderRecorded(t)
	root := RootFor("demo", restoreStamp)
	asBeforeTheMarks(t, browser.files, root, manifest)
	lost := operationOf(t, manifest, BackupKindBind).Destination
	browser.absent = inTheDemoBackup(lost)

	files, err := BrowseBackup(context.Background(), browser, "offsite", "demo", restoreStamp, lost)
	if err != nil || len(files) != 0 {
		t.Fatalf("it opens as an empty folder: %v %v", names(files), err)
	}
	report, err := takeBack(t, browser, app, lost)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Missing) != 1 || len(report.Restored) != 0 || len(*made) != 1 || (*made)[0] != dir+"/config" {
		t.Fatalf("taken back, it is said missing: %+v %v", report, *made)
	}
}

func TestTheVerificationOfAnOldBackupCountsAnAbsentFolderAsLeftOut(t *testing.T) {
	m, logPath, opts, fake := verificationFixture(t)
	lost := aFolderMarkedEmpty
	lost.Empty = false
	raw, err := stdjson.Marshal(BackupManifest{FormatVersion: BackupFormatVersion, App: opts.App, Operations: []BackupOperation{aFolderWithFiles, lost}})
	if err != nil {
		t.Fatal(err)
	}
	fake.manifest = raw
	client := &inspectedClient{fakeVerificationClient: fake, absent: whereTheSecondFolderIs}

	if _, err := m.start(logPath, opts, client); err != nil {
		t.Fatal(err)
	}
	record := awaitVerification(t, m, logPath)

	if record.Status != "passed" || record.SkippedCount != 1 || record.CheckedOperations != 1 {
		t.Fatalf("the rest is read back, and the absent folder is said left out: %+v", record)
	}
}

// The failure alone is not enough: the folder has to be absent from a destination
// that still gives the manifest back.
func TestAnOldBackupStillFailsWhenTheFolderIsThereAfterAll(t *testing.T) {
	logInTempDir(t)
	atTheDefaultDataRoot(t)
	makeRestoredFolderRecorded(t)

	var manifest BackupManifest
	if err := stdjson.Unmarshal(manifestOf("/var/lib/casaos/1"), &manifest); err != nil {
		t.Fatal(err)
	}
	root := RootFor(SystemBackupName, restoreStamp)
	files := map[string][]byte{}
	asBeforeTheMarks(t, files, root, manifest)
	restorer := &absentRestorer{fakeRestorer: &fakeRestorer{files: files}, absent: path.Join(root, "binds/1"), there: true}

	if _, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, SystemRestoreOptions{Destination: "offsite", Stamp: restoreStamp}); err == nil {
		t.Fatal("a folder that is there and did not come back is a failure")
	}
}

func TestAnAppRestoreOfABackupTakenNowStillFailsOnALostFolder(t *testing.T) {
	logInTempDir(t)
	made := makeRestoredFolderRecorded(t)
	app, _ := appWithOneBindAndOneVolume(t)
	restorer, manifest := backupOf(t, app)
	lost := path.Join(RootFor("demo", restoreStamp), operationOf(t, manifest, BackupKindBind).Destination)

	_, err := RestoreBackup(context.Background(), app, &fakeBackupDocker{mountpoints: demoMountpoints()},
		&absentRestorer{fakeRestorer: restorer, absent: lost}, noInstall, RestoreOptions{
			Destination: "offsite", App: "demo", Stamp: restoreStamp, Containers: running("c1"),
		})

	if err == nil || len(*made) != 0 {
		t.Fatalf("the part it lost fails it: %v %v", err, *made)
	}
}

func TestOnlyABackupWithoutAnyMarkIsAnOldOne(t *testing.T) {
	for name, tc := range map[string]struct {
		manifest BackupManifest
		old      bool
	}{
		"nothing said":       {BackupManifest{Operations: []BackupOperation{aFolderWithFiles}}, true},
		"one folder marked":  {BackupManifest{Operations: []BackupOperation{aFolderWithFiles, aFolderMarkedEmpty}}, false},
		"says it marks them": {BackupManifest{MarksEmpty: true, Operations: []BackupOperation{aFolderWithFiles}}, false},
	} {
		if got := tc.manifest.unmarked(); got != tc.old {
			t.Errorf("%s: old %v, want %v", name, got, tc.old)
		}
	}
}

func TestTheVerificationOfAnOldBackupThatReadNoFolderBackIsNotAPass(t *testing.T) {
	m, logPath, opts, fake := verificationFixture(t)
	lost := aFolderMarkedEmpty
	lost.Empty = false
	compose := BackupOperation{Kind: BackupKindCompose, Destination: "compose/docker-compose.yml"}
	raw, err := stdjson.Marshal(BackupManifest{FormatVersion: BackupFormatVersion, App: opts.App, Operations: []BackupOperation{compose, lost}})
	if err != nil {
		t.Fatal(err)
	}
	fake.manifest = raw
	client := &inspectedClient{fakeVerificationClient: fake, absent: whereTheSecondFolderIs}

	if _, err := m.start(logPath, opts, client); err != nil {
		t.Fatal(err)
	}
	record := awaitVerification(t, m, logPath)

	if record.Status != "not_verifiable" || record.SkippedCount != 1 {
		t.Fatalf("no folder was read back: %+v", record)
	}
}
