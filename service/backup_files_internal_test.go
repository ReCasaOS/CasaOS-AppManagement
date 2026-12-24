package service

import (
	"context"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// filesBox is a box of its own under a temporary folder: its refused paths, its data folder,
// its lists. It returns the folder; paths are written with forward slashes.
func filesBox(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the paths of the box are Linux paths")
	}
	logInTempDir(t)
	exclusionsInTempDir(t)

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	base = filepath.ToSlash(base)
	refused := []string{}
	for _, name := range []string{"proc", "sys", "dev", "run", "tmp", "DATA", "var/lib/casaos", "var/lib/docker", "etc/shadow", "etc/gshadow"} {
		refused = append(refused, base+"/"+name)
	}
	for _, p := range refused[:len(refused)-2] {
		require.NoError(t, os.MkdirAll(p, 0o755))
	}
	require.NoError(t, os.MkdirAll(base+"/etc", 0o755))
	for _, p := range refused[len(refused)-2:] {
		require.NoError(t, os.WriteFile(p, []byte("root:$6$hash"), 0o600))
	}

	wasFixed, wasDocker, wasList := filesRefusedFixed, filesDockerLocation, FilesBackupPathsPath
	filesRefusedFixed = refused
	filesDockerLocation = func() string { return "" }
	FilesBackupPathsPath = base + "/var/lib/casaos/backups/extra-paths.json"
	t.Cleanup(func() { filesRefusedFixed, filesDockerLocation, FilesBackupPathsPath = wasFixed, wasDocker, wasList })
	systemDataRoot = base + "/var/lib/casaos"

	return base
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(path.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
}

func TestAChosenPathIsAFullPathWrittenTheShortWay(t *testing.T) {
	for _, bad := range []string{"", "etc/fstab", "/", "/etc/", "/etc/../etc/shadow", "/etc//fstab", "/etc/./fstab", "/etc/a\nb", `/etc\fstab`} {
		_, err := cleanFilesPath(bad)
		assert.ErrorIs(t, err, ErrInvalidFilesPath, "%q", bad)
	}
	got, err := cleanFilesPath("/etc/fstab")
	assert.NoError(t, err)
	assert.Equal(t, "/etc/fstab", got)
}

// Every refused path, what is under it, and a folder that holds it.
func TestEveryRefusedPathIsRefusedWithWhatIsUnderItAndWhatHoldsIt(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/proc/1/environ", "x")
	writeFile(t, base+"/DATA/AppData/x/y", "x")
	writeFile(t, base+"/var/lib/casaos/backups/restic/key", "x")

	for _, refused := range filesRefusedFixed {
		assert.ErrorIs(t, checkFilesPath(refused), ErrInvalidFilesPath, refused)
	}
	for _, p := range []string{
		base + "/proc/1/environ", base + "/DATA/AppData/x/y", base + "/var/lib/casaos/backups/restic/key",
		// they hold one
		base + "/etc", base + "/var", base + "/var/lib", base,
	} {
		assert.ErrorIs(t, SetFilesBackupPaths([]string{p}), ErrInvalidFilesPath, p)
	}
	// "/" and the box's own files (rclone's configuration...), whatever folder this runs in
	assert.ErrorIs(t, SetFilesBackupPaths([]string{"/"}), ErrInvalidFilesPath)
	assert.ErrorIs(t, checkFilesPath(rcloneConfigPath), ErrInvalidFilesPath)
	assert.ErrorIs(t, checkFilesPath(path.Dir(path.Dir(rcloneConfigPath))), ErrInvalidFilesPath)

	got, err := FilesBackupPaths()
	require.NoError(t, err)
	assert.Empty(t, got, "a refused list saves nothing")
}

func TestTheRealRefusedListHasThePlansPaths(t *testing.T) {
	for _, p := range []string{"/proc", "/sys", "/dev", "/run", "/tmp", "/DATA", "/var/lib/casaos", "/var/lib/docker", "/etc/shadow", "/etc/gshadow"} {
		assert.Contains(t, filesRefusedFixed, p)
	}
}

// A refused path kept elsewhere through a link refuses where the link leads too.
func TestARefusedPathThatIsALinkRefusesWhereItLeads(t *testing.T) {
	base := filesBox(t)
	require.NoError(t, os.RemoveAll(base+"/DATA"))
	require.NoError(t, os.MkdirAll(base+"/mnt/disk1/media", 0o755))
	require.NoError(t, os.Symlink(base+"/mnt/disk1", base+"/DATA"))

	assert.ErrorIs(t, checkFilesPath(base+"/mnt/disk1/media"), ErrInvalidFilesPath)
	assert.ErrorIs(t, checkFilesPath(base+"/mnt"), ErrInvalidFilesPath)
}

// A link is a door: neither a chosen path that is one, nor one under one.
func TestALinkOrAPathUnderOneIsRefused(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/srv/conf/app.conf", "x")
	require.NoError(t, os.Symlink(base+"/etc/shadow", base+"/srv/innocent"))
	require.NoError(t, os.Symlink(base+"/srv/conf", base+"/srv/conflink"))
	require.NoError(t, os.Symlink(base+"/srv/conf/app.conf", base+"/srv/file-link"))

	for _, p := range []string{base + "/srv/innocent", base + "/srv/conflink", base + "/srv/conflink/app.conf", base + "/srv/file-link"} {
		assert.ErrorIs(t, SetFilesBackupPaths([]string{p}), ErrInvalidFilesPath, p)
	}
	assert.NoError(t, SetFilesBackupPaths([]string{base + "/srv/conf/app.conf"}))
}

func TestAPathThatIsNotThereOrIsNoFileIsRefused(t *testing.T) {
	base := filesBox(t)
	assert.ErrorIs(t, SetFilesBackupPaths([]string{base + "/srv/nothing"}), ErrInvalidFilesPath)

	require.NoError(t, os.MkdirAll(base+"/srv", 0o755))
	listener, err := net.Listen("unix", base+"/srv/sock")
	require.NoError(t, err)
	defer listener.Close()
	assert.ErrorIs(t, SetFilesBackupPaths([]string{base + "/srv/sock"}), ErrInvalidFilesPath)
}

func TestTheListIsKeptSortedOnceAndNothingInsideAnother(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/srv/b.conf", "b")
	writeFile(t, base+"/srv/a/a.conf", "a")

	assert.ErrorIs(t, SetFilesBackupPaths([]string{base + "/srv", base + "/srv/a"}), ErrInvalidFilesPath)
	require.NoError(t, SetFilesBackupPaths([]string{" " + base + "/srv/b.conf", base + "/srv/a", base + "/srv/b.conf"}))
	got, err := FilesBackupPaths()
	require.NoError(t, err)
	assert.Equal(t, []string{base + "/srv/a", base + "/srv/b.conf"}, got)

	many := make([]string, filesBackupMaxPaths+1)
	for i := range many {
		many[i] = base + "/srv/b.conf"
	}
	assert.ErrorIs(t, SetFilesBackupPaths(many), ErrInvalidFilesPath)

	// a file edited by hand is held to the written rules
	require.NoError(t, os.WriteFile(FilesBackupPathsPath, []byte(`["etc/fstab"]`), 0o600))
	_, err = FilesBackupPaths()
	assert.ErrorIs(t, err, ErrInvalidFilesPath)
	require.NoError(t, os.WriteFile(FilesBackupPathsPath, []byte(`{`), 0o600))
	_, err = FilesBackupPaths()
	assert.Error(t, err)
}

// 1 GiB together, measured before the copy: sparse files, so nothing of it is written.
func TestTheCapIsMeasuredBeforeTheCopyAndHoldsForAllPathsTogether(t *testing.T) {
	base := filesBox(t)
	sparse := func(p string, size int64) {
		require.NoError(t, os.MkdirAll(path.Dir(p), 0o755))
		f, err := os.Create(p)
		require.NoError(t, err)
		require.NoError(t, f.Truncate(size))
		require.NoError(t, f.Close())
	}
	sparse(base+"/srv/one/big", filesBackupCap/2+1)
	sparse(base+"/srv/two", filesBackupCap/2)

	assert.NoError(t, SetFilesBackupPaths([]string{base + "/srv/one"}))
	assert.ErrorIs(t, SetFilesBackupPaths([]string{base + "/srv/one", base + "/srv/two"}), ErrFilesTooBig)

	// a list that grew since it was saved: refused before anything is copied
	require.NoError(t, writeFileSynced(FilesBackupPathsPath, []byte(`["`+base+`/srv/one", "`+base+`/srv/two"]`)))
	copier := &fakeCopier{}
	_, err := RunFilesBackup(context.Background(), copier, FilesBackupOptions{Destination: "offsite", Stamp: restoreStamp})
	assert.ErrorIs(t, err, ErrFilesTooBig)
	assert.Empty(t, copier.calls)
}

// A link inside a chosen folder is never followed; one that leads to a refused path is left out
// besides, and said. /dev/null, a masked unit, reads nothing and stays.
func TestALinkInsideAChosenFolderThatLeadsToARefusedPathIsLeftOut(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/srv/conf/app.conf", "x")
	writeFile(t, base+"/srv/other.conf", "y")
	require.NoError(t, os.Symlink(base+"/etc/shadow", base+"/srv/conf/hashes"))
	require.NoError(t, os.Symlink(base+"/DATA", base+"/srv/conf/data"))
	require.NoError(t, os.Symlink(base+"/srv/other.conf", base+"/srv/conf/other"))
	require.NoError(t, os.Symlink("/dev/null", base+"/srv/conf/masked.service"))
	require.NoError(t, SetFilesBackupPaths([]string{base + "/srv/conf"}))

	copier := &filteringCopier{}
	manifest, err := RunFilesBackup(context.Background(), copier, FilesBackupOptions{Destination: "offsite", Stamp: restoreStamp})
	require.NoError(t, err)
	require.Len(t, manifest.Operations, 1)
	assert.ElementsMatch(t, []string{"hashes", "data"}, copier.filters[0], "the copy is told to leave them out")
	assert.ElementsMatch(t, []string{"hashes", "data"}, manifest.Operations[0].Exclude)
	leftOut := []string{}
	for _, entry := range manifest.Skipped {
		if entry.Skip == filesLinkOut {
			leftOut = append(leftOut, entry.Path)
		}
	}
	assert.ElementsMatch(t, []string{base + "/srv/conf/hashes", base + "/srv/conf/data"}, leftOut)
	// the others are said: an rclone copy of a folder skips links
	kept := []string{}
	for _, entry := range manifest.Skipped {
		if entry.Skip == filesLinkKept {
			kept = append(kept, entry.Path)
		}
	}
	assert.ElementsMatch(t, []string{base + "/srv/conf/other", base + "/srv/conf/masked.service"}, kept)
}

// A link whose end cannot be told is left out: on any doubt, nothing goes.
func TestALinkThatLeadsNowhereIsLeftOut(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/srv/conf/app.conf", "x")
	require.NoError(t, os.Symlink(base+"/srv/conf/gone", base+"/srv/conf/dangling"))
	require.NoError(t, SetFilesBackupPaths([]string{base + "/srv/conf"}))

	copier := &filteringCopier{}
	manifest, err := RunFilesBackup(context.Background(), copier, FilesBackupOptions{Destination: "offsite", Stamp: restoreStamp})
	require.NoError(t, err)
	assert.Equal(t, []string{"dangling"}, manifest.Operations[0].Exclude)
}

// A refused file under another name, a hard link or a bind mount of it, refuses the backup.
func TestAHardLinkToARefusedFileRefusesTheBackup(t *testing.T) {
	base := filesBox(t)
	require.NoError(t, os.Remove(base+"/etc/shadow"))
	writeFile(t, base+"/etc/shadow", "root:$6$hash")
	writeFile(t, base+"/srv/conf/app.conf", "x")
	require.NoError(t, os.Link(base+"/etc/shadow", base+"/srv/conf/hashes"))

	assert.ErrorIs(t, SetFilesBackupPaths([]string{base + "/srv/conf"}), ErrInvalidFilesPath)
	assert.ErrorIs(t, SetFilesBackupPaths([]string{base + "/srv/conf/hashes"}), ErrInvalidFilesPath)
}

func TestAPartThatCannotBeReadRefusesTheBackup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything: run the tests as another user")
	}
	base := filesBox(t)
	writeFile(t, base+"/srv/conf/locked/secret", "x")
	require.NoError(t, os.Chmod(base+"/srv/conf/locked", 0))
	t.Cleanup(func() { _ = os.Chmod(base+"/srv/conf/locked", 0o755) })

	assert.ErrorIs(t, SetFilesBackupPaths([]string{base + "/srv/conf"}), ErrInvalidFilesPath)
}

func TestTheChosenFilesAreCopiedUnderTheirOwnName(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/etc/fstab", "UUID=1 / ext4")
	writeFile(t, base+"/srv/units/a.service", "[Unit]")
	writeFile(t, base+"/srv/units/nas/skip", "left out by the box")
	require.NoError(t, SetBackupExclusions([]string{base + "/srv/units/nas"}))
	require.NoError(t, SetFilesBackupPaths([]string{base + "/etc/fstab", base + "/srv/units"}))
	// one that is gone since it was chosen is skipped and said
	require.NoError(t, writeFileSynced(FilesBackupPathsPath, []byte(`["`+base+`/etc/fstab", "`+base+`/srv/gone", "`+base+`/srv/units"]`)))

	copier := &filteringCopier{}
	manifest, err := RunFilesBackup(context.Background(), copier, FilesBackupOptions{Destination: "offsite", Stamp: restoreStamp})
	require.NoError(t, err)
	assert.Equal(t, FilesBackupName, manifest.App)
	root := RootFor(FilesBackupName, restoreStamp)
	assert.Equal(t, []copied{
		{"file", base + "/etc/fstab", root + "/binds/1/fstab"},
		{"dir", base + "/srv/units", root + "/binds/2"},
		{"file", "", root + "/" + ManifestFileName},
	}, withoutManifestSource(copier.calls))
	assert.Equal(t, [][]string{{"nas"}}, copier.filters)
	assert.Equal(t, []string{"nas"}, manifest.Operations[1].Exclude)
	require.Len(t, manifest.Skipped, 1)
	assert.Equal(t, filesNotPresent, manifest.Skipped[0].Skip)
	assert.Equal(t, base+"/etc/fstab", manifest.Operations[0].Target, "the original path, for the restore")
}

// withoutManifestSource blanks the temporary file the manifest is written from.
func withoutManifestSource(calls []copied) []copied {
	out := slices.Clone(calls)
	for i := range out {
		if strings.HasSuffix(out[i].destination, ManifestFileName) {
			out[i].source = ""
		}
	}

	return out
}

// A list edited by hand into a refused path, or a path that became a link since it was chosen,
// copies nothing.
func TestARefusedPathAtBackupTimeCopiesNothing(t *testing.T) {
	base := filesBox(t)
	writeFile(t, base+"/srv/conf/app.conf", "x")
	for _, list := range []string{
		`["` + base + `/etc/shadow"]`,
		`["` + base + `/srv/link"]`,
	} {
		require.NoError(t, os.RemoveAll(base+"/srv/link"))
		require.NoError(t, os.Symlink(base+"/etc", base+"/srv/link"))
		require.NoError(t, writeFileSynced(FilesBackupPathsPath, []byte(list)))

		copier := &fakeCopier{}
		_, err := RunFilesBackup(context.Background(), copier, FilesBackupOptions{Destination: "offsite", Stamp: restoreStamp})
		assert.ErrorIs(t, err, ErrInvalidFilesPath, list)
		assert.Empty(t, copier.calls, list)
	}

	require.NoError(t, writeFileSynced(FilesBackupPathsPath, []byte(`[]`)))
	_, err := RunFilesBackup(context.Background(), &fakeCopier{}, FilesBackupOptions{Destination: "offsite", Stamp: restoreStamp})
	assert.ErrorIs(t, err, ErrNoFilesChosen)
}

func TestTheListIsInTheBoxsOwnBackup(t *testing.T) {
	assert.Contains(t, systemBackupPaths(), FilesBackupPathsPath)
}

// The reserved name: no app of that name is backed up as one, a rebuild installs nothing of it,
// a sync does not write there, and no app is stopped along with it.
func TestTheChosenFilesNameIsReserved(t *testing.T) {
	// any spelling filed under the same folder: spaces, slashes, case
	for _, name := range []string{FilesBackupName, "Casaos-Files", " casaos-files ", "casaos/files", "casaos:files", SystemBackupName, "casaos-restic"} {
		assert.True(t, reservedBackupName(name), name)
	}
	assert.False(t, reservedBackupName("nextcloud"))

	logInTempDir(t)
	app, _ := appWithOneBindAndOneVolume(t)
	app.Name = FilesBackupName
	copier := &fakeCopier{}
	_, err := RunBackup(context.Background(), app, &fakeBackupDocker{}, copier, BackupOptions{Destination: "offsite", Stamp: restoreStamp})
	assert.Error(t, err)
	assert.Empty(t, copier.calls)

	_, err = cleanStopWith(map[string][]string{"redis": {FilesBackupName}})
	assert.ErrorIs(t, err, ErrInvalidBackupStopWith)
}

func TestARebuildNeitherListsNorInstallsTheChosenFiles(t *testing.T) {
	useMounts(t, map[string]int64{"/": 1000})
	source := destinationWith(t, map[string]BackupManifest{
		SystemBackupName + "/box":                 {},
		FilesBackupName + "/2026-11-20T02-00-00Z": {Bytes: 10},
		"blog/s1": {},
	})
	check, err := CheckRebuild(context.Background(), source, "nas", nil)
	require.NoError(t, err)
	for _, app := range check.Apps {
		assert.NotEqual(t, FilesBackupName, app.Name)
	}

	bad := RebuildRequest{Destination: "nas", BoxStamp: "box", Apps: []RebuildApp{{Name: FilesBackupName, Stamp: "2026-11-20T02-00-00Z"}}}
	assert.Error(t, ValidateRebuild(context.Background(), source, bad))
}
