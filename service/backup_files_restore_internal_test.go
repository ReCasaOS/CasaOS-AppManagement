package service

import (
	"context"
	stdjson "encoding/json"
	iofs "io/fs"
	"os"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/restic"
)

// takenBack is one CopyBack: what of the backup, where on this host, whether modes were asked.
type takenBack struct {
	remote, sub, host string
	modes             bool
}

// filesDestination holds one backup of the chosen files and takes paths of it back.
type filesDestination struct {
	*fakeRestorer
	taken []takenBack
	// what the engine writes, when a test needs it written
	write func(hostPath string)
}

func (d *filesDestination) CopyBack(ctx context.Context, _, remotePath, sub, hostPath string) error {
	d.taken = append(d.taken, takenBack{remotePath, sub, hostPath, restic.ModesKept(ctx)})
	if d.write != nil {
		d.write(hostPath)
	}

	return nil
}

// List is what the copy of /srv/units holds at its top: a file and a folder.
func (d *filesDestination) List(_ context.Context, _, remotePath, sub string) ([]rclone.File, error) {
	if strings.HasSuffix(remotePath, "/binds/2") && sub == "" {
		return []rclone.File{{Name: "a.service"}, {Name: "sub", Directory: true}}, nil
	}

	return nil, nil
}

// filesBackupHeld is a backup of /etc/fstab (a file) and /srv/units (a folder) of base, as the
// destination holds it; edit lets a test change what its manifest says.
func filesBackupHeld(t *testing.T, base string, edit func(*BackupManifest)) *filesDestination {
	t.Helper()
	manifest := PlanBackup(FilesBackupName, []BackupEntry{
		{Kind: BackupKindBind, Path: base + "/etc/fstab", Target: base + "/etc/fstab"},
		{Kind: BackupKindBind, Path: base + "/srv/units", Target: base + "/srv/units"},
	}, nil)
	manifest.Operations[0].Directory, manifest.Operations[0].Destination = false, "binds/1/fstab"
	if edit != nil {
		edit(&manifest)
	}
	raw, err := stdjson.Marshal(manifest)
	require.NoError(t, err)

	return &filesDestination{fakeRestorer: &fakeRestorer{files: map[string][]byte{
		path.Join(RootFor(FilesBackupName, restoreStamp), ManifestFileName): raw,
	}}}
}

func restoreFilesFrom(d *filesDestination, aside string, paths ...string) (RestoreReport, error) {
	return RestoreFiles(context.Background(), d, FilesRestoreOptions{Destination: "offsite", Stamp: restoreStamp, Paths: paths, Aside: aside})
}

// Aside: under a folder of its own, root's alone, at the original path; nothing in place.
func TestARestoreAsideWritesUnderItsOwnFolderAndNothingInPlace(t *testing.T) {
	base := filesBox(t)
	d := filesBackupHeld(t, base, nil)

	aside, err := NewFilesAsideFolder(restoreStamp)
	require.NoError(t, err)
	again, err := NewFilesAsideFolder(restoreStamp)
	require.NoError(t, err)
	assert.NotEqual(t, aside, again, "a second restore never writes into the first's folder")
	for _, dir := range []string{filesRestoredFolder(), aside} {
		info, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), dir)
	}
	assert.Contains(t, aside, base+"/var/lib/casaos/restored/")

	report, err := restoreFilesFrom(d, aside, "binds/1/fstab", "binds/2/a.service")
	require.NoError(t, err)
	root := RootFor(FilesBackupName, restoreStamp)
	assert.Equal(t, []takenBack{
		{root + "/binds/1/fstab", "", aside + base + "/etc/fstab", true},
		{root + "/binds/2", "a.service", aside + base + "/srv/units/a.service", true},
	}, d.taken)
	assert.Len(t, report.Restored, 2)
	assert.NotEmpty(t, report.Notes)
	assert.NoFileExists(t, base+"/etc/fstab", "nothing written in place")

	// the box's backup leaves the folder out
	assert.NotEmpty(t, systemExcludedReason("restored"))
	require.NoError(t, EmptyFilesAside())
	assert.NoDirExists(t, filesRestoredFolder())
}

// The manifest comes from outside: a place it names that is no full clean path, or a path
// that climbs, writes nothing anywhere.
func TestARestoreAsideOfAPlaceThatIsNotOneWritesNothing(t *testing.T) {
	base := filesBox(t)
	aside, err := NewFilesAsideFolder(restoreStamp)
	require.NoError(t, err)

	for _, target := range []string{"../../etc/shadow", "etc/fstab", "/etc/../../x", ""} {
		d := filesBackupHeld(t, base, func(m *BackupManifest) { m.Operations[0].Target = target })
		_, err := restoreFilesFrom(d, aside, "binds/1/fstab")
		assert.Error(t, err, target)
		assert.Empty(t, d.taken, target)
	}
	d := filesBackupHeld(t, base, nil)
	_, err = restoreFilesFrom(d, aside, "binds/2/../../../etc")
	assert.ErrorIs(t, err, ErrBackupPathOutside)
	_, err = restoreFilesFrom(d, aside)
	assert.ErrorIs(t, err, ErrRestoreFilesNeedPaths)
	assert.Empty(t, d.taken)

	other := filesBackupHeld(t, base, func(m *BackupManifest) { m.App = "blog" })
	_, err = restoreFilesFrom(other, aside, "binds/1/fstab")
	assert.Error(t, err, "a backup of something else is not the chosen files")
}

// In place: only onto a path the list holds now, where the list says, never where the manifest
// says; over what is there (the engine does not delete).
func TestARestoreInPlaceWritesOnlyWhereTheListSays(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/etc/fstab", "now")
	writeFile(t, base+"/srv/units/a.service", "now")
	require.NoError(t, SetFilesBackupPaths([]string{base + "/etc/fstab"}))

	// /srv/units is not on the list any more: said missing, not written
	d := filesBackupHeld(t, base, nil)
	report, err := restoreFilesFrom(d, "", "binds/1/fstab", "binds/2/a.service")
	require.NoError(t, err)
	root := RootFor(FilesBackupName, restoreStamp)
	assert.Equal(t, []takenBack{{root + "/binds/1/fstab", "", base + "/etc/fstab", false}}, d.taken)
	require.Len(t, report.Missing, 1)
	assert.Equal(t, base+"/srv/units", report.Missing[0].Target)

	// a manifest that says it came from a listed path writes to that path, whatever its source
	d = filesBackupHeld(t, base, func(m *BackupManifest) { m.Operations[0].Source = base + "/etc/shadow" })
	_, err = restoreFilesFrom(d, "", "binds/1/fstab")
	require.NoError(t, err)
	assert.Equal(t, base+"/etc/fstab", d.taken[0].host)

	// and one that names a path the list does not hold writes nothing
	d = filesBackupHeld(t, base, func(m *BackupManifest) { m.Operations[0].Target = base + "/etc/shadow" })
	report, err = restoreFilesFrom(d, "", "binds/1/fstab")
	require.NoError(t, err)
	assert.Empty(t, d.taken)
	assert.Len(t, report.Missing, 1)
}

// A file of the list that is gone is put back; a path under a chosen folder whose folder is gone
// is not.
func TestARestoreInPlaceOfAFileThatIsGoneIsPutBack(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/etc/fstab", "now")
	writeFile(t, base+"/srv/units/a.service", "now")
	require.NoError(t, SetFilesBackupPaths([]string{base + "/etc/fstab", base + "/srv/units"}))
	require.NoError(t, os.Remove(base+"/etc/fstab"))

	d := filesBackupHeld(t, base, nil)
	_, err := restoreFilesFrom(d, "", "binds/1/fstab")
	require.NoError(t, err)
	assert.Len(t, d.taken, 1)

	_, err = restoreFilesFrom(d, "", "binds/2/gone/deeper.service")
	assert.ErrorIs(t, err, ErrRestoreFilesInPlace)
	assert.Len(t, d.taken, 1)
}

// In place never writes through a link, nor into a folder that holds one, nor a file over a
// folder.
func TestARestoreInPlaceRefusesLinksAndAKindThatChanged(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/etc/fstab", "now")
	writeFile(t, base+"/srv/units/a.service", "now")
	require.NoError(t, SetFilesBackupPaths([]string{base + "/etc/fstab", base + "/srv/units"}))

	// a link that appeared in the folder since
	require.NoError(t, os.Symlink(base+"/etc/shadow", base+"/srv/units/b.service"))
	d := filesBackupHeld(t, base, nil)
	for _, wanted := range []string{"binds/2", "binds/2/b.service"} {
		_, err := restoreFilesFrom(d, "", wanted)
		assert.ErrorIs(t, err, ErrRestoreFilesInPlace, wanted)
	}
	require.NoError(t, os.Remove(base+"/srv/units/b.service"))
	require.NoError(t, os.MkdirAll(base+"/elsewhere", 0o755))
	require.NoError(t, os.Symlink(base+"/elsewhere", base+"/srv/units/sub"))
	_, err := restoreFilesFrom(d, "", "binds/2/sub/x.service")
	assert.ErrorIs(t, err, ErrRestoreFilesInPlace, "nothing on the way may be a link")
	require.NoError(t, os.Remove(base+"/srv/units/sub"))

	// the chosen file is a link now
	require.NoError(t, os.Remove(base+"/etc/fstab"))
	require.NoError(t, os.Symlink(base+"/etc/shadow", base+"/etc/fstab"))
	_, err = restoreFilesFrom(d, "", "binds/1/fstab")
	assert.ErrorIs(t, err, ErrRestoreFilesInPlace)

	// a folder where the backup holds a file
	require.NoError(t, os.Remove(base+"/etc/fstab"))
	require.NoError(t, os.MkdirAll(base+"/etc/fstab", 0o755))
	_, err = restoreFilesFrom(d, "", "binds/1/fstab")
	assert.ErrorIs(t, err, ErrRestoreFilesInPlace)
	assert.Empty(t, d.taken, "nothing was written")

	// a sub-path written over what is there: a plain file, the folder clean again
	_, err = restoreFilesFrom(d, "", "binds/2/a.service")
	require.NoError(t, err)
	assert.Equal(t, base+"/srv/units/a.service", d.taken[0].host)
}

// The folder a single file is filed in stands for it, and a look inside says where each copy
// came from.
func TestTheFolderOfAFileStandsForItAndSaysWhereItCameFrom(t *testing.T) {
	base := filesBox(t)
	d := filesBackupHeld(t, base, nil)
	aside, err := NewFilesAsideFolder(restoreStamp)
	require.NoError(t, err)

	_, err = restoreFilesFrom(d, aside, "binds/1")
	require.NoError(t, err)
	require.Len(t, d.taken, 1)
	assert.Equal(t, aside+base+"/etc/fstab", d.taken[0].host)

	targets, err := BackupTargets(context.Background(), d, "offsite", FilesBackupName, restoreStamp)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"binds/1": base + "/etc/fstab", "binds/1/fstab": base + "/etc/fstab", "binds/2": base + "/srv/units",
	}, targets)
}

// Every path is checked before the first is written: a restore refused halfway would leave the
// box with half of it.
func TestARestoreInPlaceRefusedForOnePathWritesNone(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/etc/fstab", "now")
	writeFile(t, base+"/srv/units/a.service", "now")
	require.NoError(t, SetFilesBackupPaths([]string{base + "/etc/fstab", base + "/srv/units"}))
	require.NoError(t, os.Symlink(base+"/etc/shadow", base+"/srv/units/b.service"))

	d := filesBackupHeld(t, base, nil)
	_, err := restoreFilesFrom(d, "", "binds/1/fstab", "binds/2")
	assert.ErrorIs(t, err, ErrRestoreFilesInPlace)
	assert.Empty(t, d.taken, "the first path is not written when the second is refused")
}

// A backup of the list never nests one copy inside another, so one that does is not put back:
// a link the first brought back could take the second elsewhere.
func TestABackupWhoseCopiesNestIsNotPutBack(t *testing.T) {
	base := filesBox(t)
	d := filesBackupHeld(t, base, func(m *BackupManifest) { m.Operations[0].Target = base + "/srv/units/etc/fstab" })
	aside, err := NewFilesAsideFolder(restoreStamp)
	require.NoError(t, err)

	_, err = restoreFilesFrom(d, aside, "binds/1/fstab", "binds/2")
	assert.ErrorIs(t, err, ErrBackupPathOutside)
	assert.Empty(t, d.taken)
}

// Nothing is made aside through a link, nor into a folder that is not one, nor into an aside
// folder deleted since.
func TestNothingGoesAsideThroughALink(t *testing.T) {
	base := filesBox(t)
	aside, err := NewFilesAsideFolder(restoreStamp)
	require.NoError(t, err)
	require.NoError(t, mkdirBelow(aside, aside+"/a/b"))
	assert.DirExists(t, aside+"/a/b")
	require.NoError(t, mkdirBelow(aside, aside))

	require.NoError(t, os.MkdirAll(base+"/elsewhere", 0o700))
	require.NoError(t, os.Symlink(base+"/elsewhere", aside+"/a/link"))
	assert.ErrorIs(t, mkdirBelow(aside, aside+"/a/link"), ErrBackupPathOutside)
	assert.ErrorIs(t, mkdirBelow(aside, aside+"/a/link/c"), ErrBackupPathOutside)
	assert.NoDirExists(t, base+"/elsewhere/c", "nothing made through the link")

	writeFile(t, aside+"/file", "x")
	assert.ErrorIs(t, mkdirBelow(aside, aside+"/file/c"), ErrBackupPathOutside)

	require.NoError(t, os.RemoveAll(aside))
	assert.ErrorIs(t, mkdirBelow(aside, aside+"/a"), iofs.ErrNotExist)
	assert.NoDirExists(t, aside, "a deleted aside folder is not made again")
}

// In place, a folder goes back only where there is none, and a file never over a folder nor a
// folder over a file, at any depth: an engine would put one over the other and lose what was there.
func TestInPlaceAFolderGoesBackOnlyWhereThereIsNone(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/srv/units/a.service", "now")
	require.NoError(t, SetFilesBackupPaths([]string{base + "/srv/units"}))
	d := filesBackupHeld(t, base, nil)

	_, err := restoreFilesFrom(d, "", "binds/2")
	assert.ErrorIs(t, err, ErrRestoreFilesInPlace, "over the folder that is there")

	// a file of the box where the backup holds a folder
	writeFile(t, base+"/srv/units/sub", "a file now")
	_, err = restoreFilesFrom(d, "", "binds/2/sub")
	assert.ErrorIs(t, err, ErrRestoreFilesInPlace)
	assert.Empty(t, d.taken)

	// gone, it is put back whole
	require.NoError(t, os.RemoveAll(base+"/srv/units"))
	_, err = restoreFilesFrom(d, "", "binds/2")
	require.NoError(t, err)
	assert.Equal(t, base+"/srv/units", d.taken[0].host)
}

// Two paths of one copy, one inside the other: what the first brought back is not written through.
func TestAnOverlappingPathIsNotPutAsideThroughALinkTheFirstBroughtBack(t *testing.T) {
	base := filesBox(t)
	d := filesBackupHeld(t, base, nil)
	d.write = func(hostPath string) {
		if strings.HasSuffix(hostPath, "/srv/units") {
			require.NoError(t, os.MkdirAll(hostPath, 0o700))
			require.NoError(t, os.Symlink(base+"/etc", hostPath+"/sub"))
		}
	}
	aside, err := NewFilesAsideFolder(restoreStamp)
	require.NoError(t, err)

	_, err = restoreFilesFrom(d, aside, "binds/2", "binds/2/sub")
	assert.ErrorIs(t, err, ErrBackupPathOutside)
	require.Len(t, d.taken, 1, "the second path is not copied onto the link")
}

// A restore held from before its aside folder is made: emptying meanwhile is refused, and the
// restore runs under the hold without taking the lock again.
func TestARestoreHeldBeforeItsFolderIsMadeKeepsIt(t *testing.T) {
	base := filesBox(t)
	release, err := HoldFilesRestore()
	require.NoError(t, err)
	_, err = HoldFilesRestore()
	assert.ErrorIs(t, err, ErrFilesRestoreRunning)
	aside, err := NewFilesAsideFolder(restoreStamp)
	require.NoError(t, err)
	assert.ErrorIs(t, EmptyFilesAside(), ErrFilesRestoreRunning)

	d := filesBackupHeld(t, base, nil)
	_, err = RestoreFiles(context.Background(), d, FilesRestoreOptions{Destination: "offsite", Stamp: restoreStamp, Paths: []string{"binds/1/fstab"}, Aside: aside, Held: true})
	require.NoError(t, err)
	assert.Len(t, d.taken, 1)
	release()
	require.NoError(t, EmptyFilesAside())
}

// What was put aside is not deleted under a restore that writes there.
func TestTheAsideFolderIsNotEmptiedDuringARestore(t *testing.T) {
	filesBox(t)
	_, err := NewFilesAsideFolder(restoreStamp)
	require.NoError(t, err)

	filesRestoreMu.Lock()
	assert.ErrorIs(t, EmptyFilesAside(), ErrFilesRestoreRunning)
	assert.DirExists(t, filesRestoredFolder())
	filesRestoreMu.Unlock()

	require.NoError(t, EmptyFilesAside())
	assert.NoDirExists(t, filesRestoredFolder())
}
