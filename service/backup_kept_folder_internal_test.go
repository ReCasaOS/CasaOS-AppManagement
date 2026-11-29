package service

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"path"
	"testing"
)

// keptRestorer is a destination with a repository: it may hold the folders that
// held no file, as they were.
type keptRestorer struct {
	*fakeRestorer
	kept  bool
	fail  error
	asked []string
}

func (k *keptRestorer) RestoreKeptFolder(_ context.Context, _, _, hostPath string) (bool, error) {
	k.asked = append(k.asked, hostPath)

	return k.kept, k.fail
}

func TestABoxRestoreAsksTheRepositoryForAMarkedFolder(t *testing.T) {
	refused := errors.New("the repository refused it")
	for name, tc := range map[string]struct {
		kept bool
		fail error
	}{
		"kept by the repository": {kept: true},
		"not held":               {},
		"the repository fails":   {fail: refused},
	} {
		t.Run(name, func(t *testing.T) {
			logInTempDir(t)
			atTheDefaultDataRoot(t)
			made := makeRestoredFolderRecorded(t)

			var manifest BackupManifest
			if err := stdjson.Unmarshal(manifestOf("/var/lib/casaos/1"), &manifest); err != nil {
				t.Fatal(err)
			}
			manifest.Operations[0].Empty = true
			raw, _ := stdjson.Marshal(manifest)
			files := map[string][]byte{path.Join(RootFor(SystemBackupName, restoreStamp), ManifestFileName): raw}
			restorer := &keptRestorer{fakeRestorer: &fakeRestorer{files: files}, kept: tc.kept, fail: tc.fail}

			_, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, SystemRestoreOptions{Destination: "offsite", Stamp: restoreStamp})

			if !errors.Is(err, tc.fail) {
				t.Fatalf("err %v, want %v", err, tc.fail)
			}
			if len(restorer.asked) != 1 || restorer.asked[0] != "/var/lib/casaos/1" || len(restorer.restored) != 0 {
				t.Fatalf("the repository is asked for it, and nothing else: %v %+v", restorer.asked, restorer.restored)
			}
			if len(*made) != 1 {
				t.Fatalf("the folder is made once, before the repository is asked: %v", *made)
			}
		})
	}
}

func TestAnAppRestoreAsksTheRepositoryForAMarkedFolder(t *testing.T) {
	logInTempDir(t)
	made := makeRestoredFolderRecorded(t)
	app, dir := appWithOneBindAndOneVolume(t)
	restorer, manifest := backupOf(t, app)
	for i, operation := range manifest.Operations {
		if operation.Kind == BackupKindBind && operation.Directory {
			manifest.Operations[i].Empty = true
		}
	}
	raw, err := stdjson.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	restorer.files[path.Join(RootFor("demo", restoreStamp), ManifestFileName)] = raw
	repository := &keptRestorer{fakeRestorer: restorer, kept: true}

	if _, err := RestoreBackup(context.Background(), app, &fakeBackupDocker{mountpoints: demoMountpoints()}, repository, noInstall, RestoreOptions{
		Destination: "offsite", App: "demo", Stamp: restoreStamp, Containers: running("c1"),
	}); err != nil {
		t.Fatal(err)
	}

	if len(repository.asked) != 1 || repository.asked[0] != dir+"/config" || len(*made) != 1 {
		t.Fatalf("asked %v, made %v", repository.asked, *made)
	}
}
