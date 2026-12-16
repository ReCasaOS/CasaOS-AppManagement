package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

func TestARestoredMasterIsSaidToBeAsOfTheBackup(t *testing.T) {
	was := fleetDir
	fleetDir = t.TempDir()
	t.Cleanup(func() { fleetDir = was })
	fleetOp := []BackupOperation{{Target: fleetDir, Directory: true}}

	// no fleet folder in what came back: nothing to say
	_, ok := masterCameBack([]BackupOperation{{Target: "/etc/casaos"}}, "2026-12-01T10-00-00Z")
	assert.Assert(t, !ok)

	// the folder came back without a master on: a member, or no role
	_, ok = masterCameBack(fleetOp, "2026-12-01T10-00-00Z")
	assert.Assert(t, !ok)
	assert.NilError(t, os.WriteFile(filepath.Join(fleetDir, "master.json"), []byte(`{"enabled":false}`), 0o600))
	_, ok = masterCameBack(fleetOp, "2026-12-01T10-00-00Z")
	assert.Assert(t, !ok)

	assert.NilError(t, os.WriteFile(filepath.Join(fleetDir, "master.json"), []byte(`{"enabled":true,"boxes":[]}`), 0o600))
	asOf, ok := masterCameBack(fleetOp, "2026-12-01T10-00-00Z")
	assert.Assert(t, ok)
	assert.Equal(t, asOf, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	assert.Assert(t, strings.Contains(masterAsOfNote(asOf), "as it was on 2026-12-01"))

	// a fleet folder empty at backup brought no master back: the one here stayed
	_, ok = masterCameBack([]BackupOperation{{Target: fleetDir, Directory: true, Empty: true}}, "2026-12-01T10-00-00Z")
	assert.Assert(t, !ok)

	// a stamp of another shape still gives the note, without a date
	asOf, ok = masterCameBack(fleetOp, "odd")
	assert.Assert(t, ok && asOf.IsZero())
	assert.Assert(t, strings.Contains(masterAsOfNote(asOf), "the day of this backup"))
}

// A restore of a backup older than the box's last change of master keeps the
// box's fleet files; a newer one, or a box that never changed master, takes the
// backup's.
func TestARestoreKeepsTheFleetFilesOfALaterChangeOfMaster(t *testing.T) {
	base := t.TempDir()
	was, wasKept := fleetDir, fleetKeptDir
	fleetDir, fleetKeptDir = filepath.Join(base, "fleet"), filepath.Join(base, "fleet-kept")
	t.Cleanup(func() { fleetDir, fleetKeptDir = was, wasKept })
	write := func(name, body string) {
		assert.NilError(t, os.MkdirAll(fleetDir, 0o700))
		assert.NilError(t, os.WriteFile(filepath.Join(fleetDir, name), []byte(body), 0o600))
	}
	restore := func(files map[string]string) { // what a mirror leaves: the backup's files only
		assert.NilError(t, os.RemoveAll(fleetDir))
		for name, body := range files {
			write(name, body)
		}
	}
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(fleetDir, name)); return string(b) }

	// no change of master here: nothing kept, the backup's files stay
	write("member.json", `{"master_url":"https://100.64.0.7"}`)
	gen, err := keepFleetAside()
	assert.NilError(t, err)
	assert.Equal(t, gen, 0)

	// the old master (now a member of gen 1) restored from a backup where it was the master
	write("member.json", `{"master_url":"https://100.64.0.8","gen":1}`)
	gen, err = keepFleetAside()
	assert.NilError(t, err)
	assert.Equal(t, gen, 1)
	restore(map[string]string{"master.json": `{"enabled":true}`, "relay.json": `{"secret":"s"}`})
	kept, err := settleFleet(gen, nil)
	assert.NilError(t, err)
	assert.Assert(t, kept)
	assert.Equal(t, read("member.json"), `{"master_url":"https://100.64.0.8","gen":1}`)
	assert.Equal(t, read("master.json")+read("relay.json"), "")
	_, statErr := os.Stat(fleetKeptDir)
	assert.Assert(t, os.IsNotExist(statErr))

	// a backup taken after the change: the backup's files
	gen, err = keepFleetAside()
	assert.NilError(t, err)
	restore(map[string]string{"member.json": `{"master_url":"https://100.64.0.9","gen":2}`})
	kept, err = settleFleet(gen, nil)
	assert.NilError(t, err)
	assert.Assert(t, !kept)
	assert.Equal(t, read("member.json"), `{"master_url":"https://100.64.0.9","gen":2}`)
	_, statErr = os.Stat(fleetKeptDir)
	assert.Assert(t, os.IsNotExist(statErr))

	// a restore that failed halfway: this box's files back
	gen, err = keepFleetAside()
	assert.NilError(t, err)
	restore(map[string]string{"member.json": `{"master_url":"https://half`})
	kept, err = settleFleet(gen, errors.New("cut"))
	assert.NilError(t, err)
	assert.Assert(t, kept)
	assert.Equal(t, read("member.json"), `{"master_url":"https://100.64.0.9","gen":2}`)
}

// A restore killed between keeping the fleet files aside and settling them: the
// backup's older files are live, this box's newer ones in fleet-kept. The next
// start puts them back, and so does the next restore when that start could not.
func TestFleetFilesHeldByACutRestoreComeBack(t *testing.T) {
	base := t.TempDir()
	was, wasKept := fleetDir, fleetKeptDir
	fleetDir, fleetKeptDir = filepath.Join(base, "fleet"), filepath.Join(base, "fleet-kept")
	t.Cleanup(func() { fleetDir, fleetKeptDir = was, wasKept })
	write := func(body string) {
		assert.NilError(t, os.RemoveAll(fleetDir))
		assert.NilError(t, os.MkdirAll(fleetDir, 0o700))
		assert.NilError(t, os.WriteFile(filepath.Join(fleetDir, "member.json"), []byte(body), 0o600))
	}
	read := func() string { b, _ := os.ReadFile(filepath.Join(fleetDir, "member.json")); return string(b) }
	own, backups := `{"master_url":"https://100.64.0.8","gen":2}`, `{"master_url":"https://100.64.0.7","gen":1}`
	cut := func() {
		write(own)
		gen, err := keepFleetAside()
		assert.NilError(t, err)
		assert.Equal(t, gen, 2)
		write(backups) // the restore copied the backup's, then was killed
	}

	// the next start
	moduleDirs(t)
	useRebuildFile(t)
	cut()
	Rebuilder{Units: &fakeUnits{}}.RecoverAtStart()
	assert.Equal(t, read(), own)
	_, err := os.Stat(fleetKeptDir)
	assert.Assert(t, os.IsNotExist(err))

	// the next restore, the start's put-back missed: the gen it keeps is this box's, not the backup's
	cut()
	gen, err := keepFleetAside()
	assert.NilError(t, err)
	assert.Equal(t, gen, 2)
	assert.Equal(t, read(), own)
	write(backups)
	kept, err := settleFleet(gen, nil)
	assert.NilError(t, err)
	assert.Assert(t, kept)
	assert.Equal(t, read(), own)
}

// The list of the kept copies cannot be removed once the restored files are the
// newer ones: settling says so, since the next start would put the older back.
func TestSettlingSaysWhenTheKeptListStays(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes the list from a read-only folder")
	}
	base := t.TempDir()
	was, wasKept := fleetDir, fleetKeptDir
	fleetDir, fleetKeptDir = filepath.Join(base, "fleet"), filepath.Join(base, "fleet-kept")
	t.Cleanup(func() { fleetDir, fleetKeptDir = was, wasKept })
	write := func(body string) {
		assert.NilError(t, os.RemoveAll(fleetDir))
		assert.NilError(t, os.MkdirAll(fleetDir, 0o700))
		assert.NilError(t, os.WriteFile(filepath.Join(fleetDir, "member.json"), []byte(body), 0o600))
	}
	write(`{"master_url":"https://100.64.0.7","gen":1}`)
	gen, err := keepFleetAside()
	assert.NilError(t, err)
	write(`{"master_url":"https://100.64.0.8","gen":2}`)
	assert.NilError(t, os.Chmod(fleetKeptDir, 0o500))
	t.Cleanup(func() { os.Chmod(fleetKeptDir, 0o700) })

	kept, err := settleFleet(gen, nil)
	assert.Assert(t, err != nil)
	assert.Assert(t, !kept)
}

// Two restores of the box asked at once run one after the other: the second
// starts copying only once the first is over.
func TestRestoresOfTheBoxRunOneAtATime(t *testing.T) {
	moduleDirs(t)
	release, entered := make(chan struct{}), make(chan string, 2)
	first := boxBackupWith(t, map[string]string{"mcp.json": "A"}, etcOperation)
	first.onDir = func(string) { entered <- "first"; <-release }
	second := boxBackupWith(t, map[string]string{"mcp.json": "B"}, etcOperation)
	second.onDir = func(string) { entered <- "second" }

	done := make(chan error, 2)
	go func() {
		_, err := RestoreSystemBackup(context.Background(), first, &fakeUnits{}, boxRestore)
		done <- err
	}()
	assert.Equal(t, <-entered, "first")
	go func() {
		_, err := RestoreSystemBackup(context.Background(), second, &fakeUnits{}, boxRestore)
		done <- err
	}()
	select {
	case who := <-entered:
		t.Fatalf("%s restore copied while the first ran", who)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	assert.NilError(t, <-done)
	assert.Equal(t, <-entered, "second")
	assert.NilError(t, <-done)
}
