package service

import (
	"reflect"
	"testing"
)

func TestOnlyTheAppsOwnFoldersAreCovered(t *testing.T) {
	inv := []BackupEntry{
		{Kind: BackupKindBind, Path: "/DATA/AppData/immich/pgdata"},
		{Kind: BackupKindBind, Path: "/DATA/AppData/immich"},
		{Kind: BackupKindVolume, Volume: "immich_model-cache", Path: "/var/lib/docker/volumes/immich_model-cache/_data"},
		{Kind: BackupKindBind, Path: "/DATA/Media/Photos"},
		{Kind: BackupKindBind, Path: "/DATA/AppData/immich-other/x"},
		{Kind: BackupKindBind, Path: "/DATA/AppData/immich/cache", Skip: "a cache"},
	}

	covered, notCovered := beforeUpdateEntries("immich", inv)

	if want := []BackupEntry{inv[0], inv[1], inv[2]}; !reflect.DeepEqual(covered, want) {
		t.Errorf("covered = %+v, want %+v", covered, want)
	}
	if want := []BackupEntry{inv[3], inv[4]}; !reflect.DeepEqual(notCovered, want) {
		t.Errorf("notCovered = %+v, want %+v", notCovered, want)
	}
}

func TestAnAppWithNothingOfItsOwnIsAllNotCovered(t *testing.T) {
	inv := []BackupEntry{{Kind: BackupKindBind, Path: "/DATA/Downloads"}}

	covered, notCovered := beforeUpdateEntries("immich", inv)

	if len(covered) != 0 {
		t.Errorf("covered = %+v, want none", covered)
	}
	if len(notCovered) != 1 || notCovered[0].Path != "/DATA/Downloads" {
		t.Errorf("notCovered = %+v, want [/DATA/Downloads]", notCovered)
	}
}

func TestComposeAndEnvAreNeitherCoveredNorNotCovered(t *testing.T) {
	inv := []BackupEntry{
		{Kind: BackupKindCompose, Path: "/var/lib/casaos/apps/immich/docker-compose.yml"},
		{Kind: BackupKindEnv, Path: "/var/lib/casaos/apps/immich/.env"},
	}

	covered, notCovered := beforeUpdateEntries("immich", inv)

	if len(covered) != 0 || len(notCovered) != 0 {
		t.Errorf("covered = %+v, notCovered = %+v, want both empty", covered, notCovered)
	}
}

func TestAPathThatLeavesTheAppsFolderIsNotCovered(t *testing.T) {
	inv := []BackupEntry{{Kind: BackupKindBind, Path: "/DATA/AppData/immich/../Media"}}

	covered, notCovered := beforeUpdateEntries("immich", inv)

	if len(covered) != 0 || !reflect.DeepEqual(notCovered, inv) {
		t.Errorf("covered = %+v, notCovered = %+v", covered, notCovered)
	}
}
