package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/docker/compose/v5/pkg/api"
	"gotest.tools/v3/assert"
)

// A put back writes the compose files and the .env only where the app has them now.
func TestAPutBackWritesOnlyTheAppsOwnFiles(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
	m, err := take(t, f, false)
	assert.NilError(t, err)
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("two"), 0o644))
	elsewhere := filepath.Join(filepath.Dir(f.data), "elsewhere.yml")
	assert.NilError(t, os.WriteFile(elsewhere, []byte("keep"), 0o644))

	m.Files = append([]BeforeUpdateEntry(nil), m.Files...)
	m.Files[0].Path = elsewhere

	err = putBeforeUpdateDataBack(context.Background(), f.app, m)
	assert.Assert(t, errors.Is(err, errNothingPutBack), "%v", err)
	assert.Equal(t, readText(t, elsewhere), "keep")
	assert.Equal(t, readText(t, filepath.Join(f.data, "a.txt")), "two")
}

func readText(t *testing.T, p string) string {
	t.Helper()
	text, err := os.ReadFile(p)
	assert.NilError(t, err)
	return string(text)
}

// The copy's own files are checked before they are used: a saved compose file that differs
// from the one taken, or checksums that are missing, put nothing back.
func TestACopyWhoseFilesChangedIsNotUsed(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, m BeforeUpdateManifest){
		"a saved compose file edited": func(t *testing.T, m BeforeUpdateManifest) {
			assert.NilError(t, os.WriteFile(filepath.Join(beforeUpdateDir("web"), m.Files[0].Copy), []byte("services: {x: {}}\n"), 0o644))
		},
		"the saved .env edited": func(t *testing.T, m BeforeUpdateManifest) {
			assert.NilError(t, os.WriteFile(filepath.Join(beforeUpdateDir("web"), "compose", ".env"), []byte("A=2\n"), 0o600))
		},
		"the manifest edited": func(t *testing.T, m BeforeUpdateManifest) {
			p := filepath.Join(beforeUpdateDir("web"), beforeUpdateManifestFile)
			text := readText(t, p)
			assert.NilError(t, os.WriteFile(p, []byte(text+" "), 0o600))
		},
		"the checksums missing": func(t *testing.T, m BeforeUpdateManifest) {
			assert.NilError(t, os.Remove(beforeUpdateSumPath("web")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCopyFixture(t)
			assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
			m, err := take(t, f, false)
			assert.NilError(t, err)
			assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("two"), 0o644))
			assert.NilError(t, os.WriteFile(f.app.ComposeFiles[0], []byte("services: {y: {}}\n"), 0o644))

			change(t, m)

			_, err = readCheckedBeforeUpdateCopy("web")
			assert.Assert(t, errors.Is(err, ErrCopyChanged), "%v", err)
			assert.ErrorContains(t, err, "the copy before the update was changed since it was taken")
			if name != "the manifest edited" {
				err = putBeforeUpdateDataBack(context.Background(), f.app, m)
				assert.Assert(t, errors.Is(err, ErrCopyChanged), "%v", err)
				assert.Assert(t, errors.Is(err, errNothingPutBack), "%v", err)
			}
			assert.Equal(t, readText(t, filepath.Join(f.data, "a.txt")), "two")
			assert.Equal(t, readText(t, f.app.ComposeFiles[0]), "services: {y: {}}\n")
		})
	}
}

// The go-back reads the copy only once it is checked: nothing is stopped or written.
func TestAGoBackToACopyThatChangedTouchesNothing(t *testing.T) {
	r, updated := updatedRig(t)
	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.NilError(t, os.WriteFile(filepath.Join(beforeUpdateDir("web"), m.Files[0].Copy), []byte(r.newCompose+"# edited\n"), 0o600))

	err = updated.RestoreBeforeUpdate(context.Background())
	assert.Assert(t, errors.Is(err, ErrCopyChanged), "%v", err)
	err = updated.StartRestoreBeforeUpdate(context.Background())
	assert.Assert(t, errors.Is(err, ErrCopyChanged), "%v", err)
	untilIdle(t, "web")

	assert.Equal(t, len(r.compose.calls), 0)
	assert.Equal(t, r.read(t, r.db), "v2")
	assert.Equal(t, r.read(t, r.composeFile), r.newCompose)
	assert.Equal(t, rolledBackFrom(t, "web"), "")
}

// /DATA not mounted yet at start: the copies cannot be listed, so no tag is taken for an orphan.
func TestTheStartReleasesNoTagWhenTheCopiesCannotBeListed(t *testing.T) {
	r, _ := updatedRig(t)
	was := ListComposeStacks
	t.Cleanup(func() { ListComposeStacks = was })
	ListComposeStacks = func(context.Context) ([]api.Stack, error) { return []api.Stack{{ID: "web"}}, nil }
	r.daemon.tags["recasaos-before-update/gone:app-20250101T000000.000Z"] = "sha256:gone"
	held := map[string]string{}
	for tag, id := range r.daemon.tags {
		held[tag] = id
	}
	r.daemon.removed = nil

	for name, root := range map[string]string{
		"missing":   filepath.Join(t.TempDir(), "missing"),
		"not a dir": filepath.Join(t.TempDir(), "file"),
	} {
		if name == "not a dir" {
			assert.NilError(t, os.WriteFile(root, nil, 0o600))
		}
		BeforeUpdateRoot = root

		CleanBeforeUpdateCopies(context.Background())

		assert.DeepEqual(t, r.daemon.tags, held)
		assert.Equal(t, len(r.daemon.removed), 0, name)
	}
}

// The room counts what a covered link leads to, which is what the copy takes.
func TestTheRoomCountsWhatACoveredLinkLeadsTo(t *testing.T) {
	f := newCopyFixture(t)
	disk := filepath.Join(beforeUpdateLinkRoots[0], "disk", "db")
	assert.NilError(t, os.MkdirAll(disk, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(disk, "x"), []byte("12345"), 0o644))
	link := filepath.Join(f.data, "db")
	assert.NilError(t, os.Symlink(disk, link))
	wasDisk := diskOf
	t.Cleanup(func() { diskOf = wasDisk })
	diskOf = func(string) (string, int64, int64, error) { return "/DATA", 90 << 30, 100 << 30, nil }

	room, err := f.app.beforeUpdateRoom(context.Background(), []BackupEntry{{Kind: BackupKindBind, Path: link}})
	assert.NilError(t, err)
	assert.Equal(t, room.Need, int64(5))
}

// A link in the app's folder to a shared folder of the storage is not the app's: it is
// neither copied nor put back. A link to another disk is; a folder inside another covered
// one is copied once, with it.
func TestTheCoveredEntriesOfAnApp(t *testing.T) {
	root := t.TempDir()
	wasData, wasStorage := appDataRoot, beforeUpdateStorageRoot
	t.Cleanup(func() { appDataRoot, beforeUpdateStorageRoot = wasData, wasStorage })
	beforeUpdateStorageRoot = filepath.Join(root, "DATA")
	appDataRoot = filepath.Join(beforeUpdateStorageRoot, "AppData")

	own := filepath.Join(appDataRoot, "web")
	media := filepath.Join(beforeUpdateStorageRoot, "Media")
	other := filepath.Join(appDataRoot, "other")
	disk := filepath.Join(root, "mnt", "disk", "db")
	for _, d := range []string{filepath.Join(own, "conf", "db"), media, other, disk} {
		assert.NilError(t, os.MkdirAll(d, 0o755))
	}
	links := map[string]string{"media": media, "other": other, "db2": disk, "inner": filepath.Join(own, "conf")}
	for name, target := range links {
		assert.NilError(t, os.Symlink(target, filepath.Join(own, name)))
	}
	bind := func(p string) BackupEntry { return BackupEntry{Kind: BackupKindBind, Path: p} }
	volume := BackupEntry{Kind: BackupKindVolume, Volume: "db", Path: filepath.Join(beforeUpdateStorageRoot, "docker", "volumes", "web_db", "_data")}
	shared := bind(filepath.Join(root, "DATA", "Downloads"))

	covered, notCovered := settleBeforeUpdateCovered("web",
		[]BackupEntry{
			bind(filepath.Join(own, "conf", "db")), bind(filepath.Join(own, "conf")), bind(filepath.Join(own, "media")),
			bind(filepath.Join(own, "other")), bind(filepath.Join(own, "db2")), bind(filepath.Join(own, "inner")), volume,
		},
		[]BackupEntry{shared})

	paths := func(es []BackupEntry) []string {
		out := []string{}
		for _, e := range es {
			out = append(out, e.Path)
		}
		return out
	}
	assert.DeepEqual(t, paths(covered), []string{filepath.Join(own, "conf"), filepath.Join(own, "db2"), volume.Path})
	assert.DeepEqual(t, paths(notCovered), []string{shared.Path, filepath.Join(own, "media"), filepath.Join(own, "other")})
}

// A backup that keeps the app running only marks it: a go-back waits for it, as for a restore.
func TestAGoBackWaitsForABackupThatOnlyMarksTheApp(t *testing.T) {
	for _, kind := range []string{"backup", "restore"} {
		t.Run(kind, func(t *testing.T) {
			r, updated := updatedRig(t)
			done := markInProgress("web", kind)

			err := updated.RestoreBeforeUpdate(context.Background())
			done()
			var busy ErrAppBusy
			assert.Assert(t, errors.As(err, &busy), "%v", err)
			assert.Equal(t, busy.Running, kind)
			assert.Equal(t, len(r.compose.calls), 0)
			assert.Equal(t, r.read(t, r.db), "v2")
		})
	}
}

// The owner went back after the night read its state: the night does not update the app.
func TestTheNightLeavesAnAppItsOwnerJustWentBackFrom(t *testing.T) {
	r := newGateRig(t, nil)
	setRolledBackFrom("web", "app:latest@sha256:aa")

	_, err := r.app.UpdateNow(withNightRolledBack(context.Background(), ""), false)
	var busy ErrAppBusy
	assert.Assert(t, errors.As(err, &busy), "%v", err)
	assert.Equal(t, len(r.compose.calls), 0)
}
