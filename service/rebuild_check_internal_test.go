package service

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeRebuildSource is a destination: folders listed by Runs, files read by Fetch.
type fakeRebuildSource struct {
	*fakeRestorer
	runs map[string][]string
	fail error
}

func (f fakeRebuildSource) Runs(_, app string) ([]string, error) {
	if f.fail != nil {
		return nil, f.fail
	}

	return f.runs[app], nil
}

func destinationWith(t *testing.T, manifests map[string]BackupManifest) fakeRebuildSource {
	t.Helper()
	source := fakeRebuildSource{fakeRestorer: &fakeRestorer{files: map[string][]byte{}}, runs: map[string][]string{}}
	for root, manifest := range manifests {
		app, stamp := splitRoot(root)
		if _, known := source.runs[app]; !known {
			source.runs[""] = append(source.runs[""], app)
		}
		source.runs[app] = append(source.runs[app], stamp)
		manifest.FormatVersion, manifest.App = BackupFormatVersion, app
		raw, err := stdjson.Marshal(manifest)
		require.NoError(t, err)
		source.files[root+"/"+ManifestFileName] = raw
	}

	return source
}

func splitRoot(root string) (string, string) {
	for i := range root {
		if root[i] == '/' {
			return root[:i], root[i+1:]
		}
	}

	return root, ""
}

func useMounts(t *testing.T, free map[string]int64) {
	t.Helper()
	wasMounts, wasFree := mountPoints, freeBytes
	mountPoints = func() ([]string, error) {
		var points []string
		for point := range free {
			points = append(points, point)
		}

		return points, nil
	}
	freeBytes = func(point string) (int64, error) { return free[point], nil }
	t.Cleanup(func() { mountPoints, freeBytes = wasMounts, wasFree })
}

func folder(source string) BackupOperation {
	return BackupOperation{Kind: BackupKindBind, Source: source, Directory: true}
}

func TestAPathUnderAnUnmountedFolderIsAbsent(t *testing.T) {
	mounts := []string{"/", "/mnt/disk1", "/mnt/nas/share"}
	present := []string{"/mnt/disk1/x", "/mnt/disk1", "/mnt/nas/share/y", "/DATA/x", "/var/lib/casaos/apps/blog"}
	absent := []string{"/mnt/disk2/z", "/mnt/nas/other", "/media/usb/a", "/mnt/disk10"}

	assert.Equal(t, absent, absentPaths(append(append([]string{}, present...), absent...), mounts))
}

func TestTheCheckListsAppsOldestFirstAndNotTheBox(t *testing.T) {
	useMounts(t, map[string]int64{"/": 1000, "/mnt/disk1": 500})
	source := destinationWith(t, map[string]BackupManifest{
		SystemBackupName + "/2026-11-01T02-00-00Z": {},
		SystemBackupName + "/2026-11-28T02-00-00Z": {},
		"blog/2026-11-20T02-00-00Z":                {Bytes: 100, Operations: []BackupOperation{folder("/mnt/disk1/blog")}},
		"blog/2026-11-10T02-00-00Z":                {Bytes: 999},
		"zeta/2026-11-15T02-00-00Z":                {Bytes: 40, Operations: []BackupOperation{folder("/DATA/AppData/zeta"), folder("/mnt/gone/media")}},
	})

	check, err := CheckRebuild(context.Background(), source, "nas", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"2026-11-28T02-00-00Z", "2026-11-01T02-00-00Z"}, check.BoxStamps)
	require.Len(t, check.Apps, 2)
	assert.Equal(t, "zeta", check.Apps[0].Name)
	assert.Equal(t, "2026-11-15T02-00-00Z", check.Apps[0].Stamp)
	assert.Equal(t, []string{"/mnt/gone/media"}, check.Apps[0].Missing)
	assert.Equal(t, "blog", check.Apps[1].Name)
	assert.Equal(t, "2026-11-20T02-00-00Z", check.Apps[1].Stamp)
	assert.Equal(t, int64(100), check.Apps[1].Bytes)
	assert.Equal(t, int64(140), check.NeedBytes)
	// "/" once, and the disk once
	assert.Equal(t, int64(1500), check.FreeBytes)
	assert.Empty(t, source.restored, "a check writes nothing")
}

func TestAnAppWithoutAReadableManifestIsSaidAndTheOthersStay(t *testing.T) {
	useMounts(t, map[string]int64{"/": 1000})
	source := destinationWith(t, map[string]BackupManifest{
		SystemBackupName + "/2026-11-28T02-00-00Z": {},
		"blog/2026-11-20T02-00-00Z":                {Bytes: 100},
	})
	source.runs[""] = append(source.runs[""], "stranger")
	source.runs["stranger"] = []string{"2026-11-01T02-00-00Z"}

	check, err := CheckRebuild(context.Background(), source, "nas", nil)
	require.NoError(t, err)
	require.Len(t, check.Apps, 2)
	assert.Equal(t, "stranger", check.Apps[0].Name)
	assert.NotEmpty(t, check.Apps[0].Unreadable)
	assert.Empty(t, check.Apps[1].Unreadable)
}

func TestUnknownSizesAreCountedNotGuessed(t *testing.T) {
	useMounts(t, map[string]int64{"/": 1000})
	source := destinationWith(t, map[string]BackupManifest{
		SystemBackupName + "/2026-11-28T02-00-00Z": {},
		"blog/2026-11-20T02-00-00Z":                {},
		"wiki/2026-11-21T02-00-00Z":                {Bytes: 7, Git: &BackupGit{}},
	})

	check, err := CheckRebuild(context.Background(), source, "nas", nil)
	require.NoError(t, err)
	assert.Equal(t, 1, check.UnknownSizes)
	assert.Equal(t, int64(7), check.NeedBytes)
	assert.False(t, check.Apps[0].Git)
	assert.True(t, check.Apps[1].Git)
}

func TestSharedFoldersAreNamed(t *testing.T) {
	useMounts(t, map[string]int64{"/": 1000})
	source := destinationWith(t, map[string]BackupManifest{
		SystemBackupName + "/2026-11-28T02-00-00Z": {},
		"a/2026-11-20T02-00-00Z":                   {Operations: []BackupOperation{folder("/DATA/Media"), folder("/DATA/AppData/a")}},
		"b/2026-11-21T02-00-00Z":                   {Operations: []BackupOperation{folder("/DATA/Media/Movies"), folder("/DATA/AppData/ab")}},
	})

	check, err := CheckRebuild(context.Background(), source, "nas", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"/DATA/Media/Movies"}, check.Shared)
}

func TestNoBoxBackupNoRebuild(t *testing.T) {
	useMounts(t, map[string]int64{"/": 1000})
	source := destinationWith(t, map[string]BackupManifest{"blog/2026-11-20T02-00-00Z": {}})

	_, err := CheckRebuild(context.Background(), source, "nas", nil)
	assert.ErrorIs(t, err, ErrNoBoxBackup)

	source.fail = errors.New("unreachable")
	_, err = CheckRebuild(context.Background(), source, "nas", nil)
	assert.ErrorContains(t, err, "unreachable")
}

// A repository whose key this box does not hold is listed as a folder like an app's: it is
// not one, and the backups inside it cannot be read without its password.
func TestARepositoryWithoutItsKeyIsSaidAndNotListedAsAnApp(t *testing.T) {
	useMounts(t, map[string]int64{"/": 1000})
	source := destinationWith(t, map[string]BackupManifest{SystemBackupName + "/2026-11-28T02-00-00Z": {}})
	source.runs[""] = append(source.runs[""], "casaos-restic")
	source.runs["casaos-restic"] = []string{"data", "index"}

	check, err := CheckRebuild(context.Background(), source, "nas", nil)
	require.NoError(t, err)
	assert.True(t, check.NeedsPassword)
	assert.Empty(t, check.Apps)

	// the box itself kept only in the repository: say the password, not that there is nothing
	only := fakeRebuildSource{fakeRestorer: &fakeRestorer{}, runs: map[string][]string{"": {"casaos-restic"}, "casaos-restic": {"data"}}}
	_, err = CheckRebuild(context.Background(), only, "nas", nil)
	assert.ErrorIs(t, err, ErrRepositoryLocked)
}

func TestOnlyWhatTheDestinationHoldsCanBeRebuilt(t *testing.T) {
	source := destinationWith(t, map[string]BackupManifest{
		SystemBackupName + "/box": {},
		"blog/s1":                 {},
	})
	ok := RebuildRequest{Destination: "nas", BoxStamp: "box", Apps: []RebuildApp{{Name: "blog", Stamp: "s1"}}}
	assert.NoError(t, ValidateRebuild(context.Background(), source, ok))

	for _, bad := range []RebuildRequest{
		{Destination: "nas", BoxStamp: "other", Apps: ok.Apps},
		{Destination: "nas", BoxStamp: "box", Apps: []RebuildApp{{Name: "blog", Stamp: "s2"}}},
		{Destination: "nas", BoxStamp: "box", Apps: []RebuildApp{{Name: "../etc", Stamp: "s1"}}},
		{Destination: "nas", BoxStamp: "box", Apps: []RebuildApp{{Name: SystemBackupName, Stamp: "box"}}},
		{Destination: "nas", BoxStamp: "box", Apps: []RebuildApp{{Name: "blog", Stamp: "s1"}, {Name: "blog", Stamp: "s1"}}},
	} {
		assert.Error(t, ValidateRebuild(context.Background(), source, bad), "%+v", bad)
	}
}

func TestMountPointsAreReadFromMountinfo(t *testing.T) {
	got := parseMountInfo("22 1 8:1 / / rw - ext4 /dev/sda1 rw\n31 22 8:17 / /mnt/my\\040disk rw - ext4 /dev/sdb1 rw\n")
	assert.Equal(t, []string{"/", "/mnt/my disk"}, got)
}

// A box that died during a backup leaves a newest run without its manifest, which is
// written last: the newest run that has one is what can be restored.
func TestTheNewestRunWithAManifestIsTaken(t *testing.T) {
	useMounts(t, map[string]int64{"/": 1000})
	source := destinationWith(t, map[string]BackupManifest{
		SystemBackupName + "/2026-11-27T02-00-00Z": {},
		"blog/2026-11-20T02-00-00Z":                {Bytes: 5},
	})
	source.runs[SystemBackupName] = append(source.runs[SystemBackupName], "2026-11-28T02-00-00Z")
	source.runs["blog"] = append(source.runs["blog"], "2026-11-28T03-00-00Z")

	check, err := CheckRebuild(context.Background(), source, "nas", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"2026-11-27T02-00-00Z"}, check.BoxStamps)
	require.Len(t, check.Apps, 1)
	assert.Equal(t, "2026-11-20T02-00-00Z", check.Apps[0].Stamp)
	assert.Empty(t, check.Apps[0].Unreadable)
}

// A folder the backup left out is still mounted by the app once installed; a volume lives
// where this box's Docker keeps it, whatever disk the old box's Docker was on.
func TestLeftOutFoldersCountAsDisksAndVolumesDoNot(t *testing.T) {
	useMounts(t, map[string]int64{"/": 1000})
	source := destinationWith(t, map[string]BackupManifest{
		SystemBackupName + "/2026-11-27T02-00-00Z": {},
		"films/2026-11-20T02-00-00Z": {
			Operations: []BackupOperation{{Kind: BackupKindVolume, Source: "/mnt/docker/volumes/films_db/_data", Directory: true}},
			Skipped:    []BackupEntry{{Kind: BackupKindBind, Path: "/mnt/disk2/films", Skip: "left out"}},
		},
	})

	check, err := CheckRebuild(context.Background(), source, "nas", map[string]bool{"films": true})
	require.NoError(t, err)
	assert.Equal(t, []string{"/mnt/disk2/films"}, check.Apps[0].Missing)
	assert.True(t, check.Apps[0].Installed)
}

// slowSource counts how many manifests are being read at once.
type slowSource struct {
	fakeRebuildSource
	mu        *sync.Mutex
	now, most *int
}

func (s slowSource) Fetch(ctx context.Context, destination, remotePath string) ([]byte, error) {
	s.mu.Lock()
	*s.now++
	*s.most = max(*s.most, *s.now)
	s.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	s.mu.Lock()
	*s.now--
	s.mu.Unlock()

	return s.fakeRebuildSource.Fetch(ctx, destination, remotePath)
}

// Read one at a time, thirty apps outlast the dashboard's wait for the answer.
func TestTheManifestsAreReadSeveralAtOnce(t *testing.T) {
	useMounts(t, map[string]int64{"/": 1000})
	manifests := map[string]BackupManifest{SystemBackupName + "/s": {}}
	for i := range 20 {
		manifests[fmt.Sprintf("app%02d/s", i)] = BackupManifest{}
	}
	source := slowSource{fakeRebuildSource: destinationWith(t, manifests), mu: &sync.Mutex{}, now: new(int), most: new(int)}

	check, err := CheckRebuild(context.Background(), source, "nas", nil)
	require.NoError(t, err)
	assert.Len(t, check.Apps, 20)
	assert.Greater(t, *source.most, 1)
	assert.LessOrEqual(t, *source.most, readsAtOnce)
}

// browsingSource is a destination whose backups can be looked into.
type browsingSource struct {
	fakeRebuildSource
	listed  []string
	files   []rclone.File
	listErr error
	// index is the VM index the backup holds, copied is what was read out of it
	index   string
	copied  []string
	copyErr error
}

func (b *browsingSource) CopyBack(_ context.Context, _, remotePath, sub, hostPath string) error {
	b.copied = append(b.copied, remotePath+" "+sub)
	if b.copyErr != nil {
		return b.copyErr
	}

	return os.WriteFile(hostPath, []byte(b.index), 0o600)
}

func (b *browsingSource) List(_ context.Context, _, remotePath, sub string) ([]rclone.File, error) {
	b.listed = append(b.listed, remotePath+" "+sub)

	return b.files, b.listErr
}

func boxWithEtc(t *testing.T) fakeRebuildSource {
	t.Helper()
	useMounts(t, map[string]int64{"/": 1000})

	return destinationWith(t, map[string]BackupManifest{
		SystemBackupName + "/2026-11-30": {Operations: []BackupOperation{
			{Source: "/var/lib/casaos/db", Target: "/var/lib/casaos/db", Destination: "binds/2", Directory: true},
			{Source: etcCasaOS, Target: etcCasaOS, Destination: "binds/1", Directory: true},
		}},
	})
}

func TestTheCheckNamesTheModulesOfTheNewestBoxBackup(t *testing.T) {
	moduleDirs(t)
	writeFiches(t, map[string]string{"virt.json": `{}`})
	source := &browsingSource{fakeRebuildSource: boxWithEtc(t), files: []rclone.File{
		{Name: "virt.json"}, {Name: "mcp.json"}, {Name: "junk.txt"}, {Name: "sub.json", Directory: true}, {Name: "../x.json"},
	}}

	check, err := CheckRebuild(context.Background(), source, "nas", nil)
	require.NoError(t, err)
	assert.Equal(t, []RebuildCheckModule{{Name: "mcp"}, {Name: "virt", Installed: true}}, check.Modules)
	assert.Equal(t, []string{SystemBackupName + "/2026-11-30/binds/1 modules"}, source.listed)
}

func TestTheCheckSaysNothingOfModulesItCannotRead(t *testing.T) {
	moduleDirs(t)
	// the listing fails: a backup with no module folder answers so
	failing := &browsingSource{fakeRebuildSource: boxWithEtc(t), listErr: errors.New("directory not found")}
	check, err := CheckRebuild(context.Background(), failing, "nas", nil)
	require.NoError(t, err)
	assert.Nil(t, check.Modules)

	// the destination cannot be looked into
	check, err = CheckRebuild(context.Background(), boxWithEtc(t), "nas", nil)
	require.NoError(t, err)
	assert.Nil(t, check.Modules)

	// the backup holds no configuration folder
	useMounts(t, map[string]int64{"/": 1000})
	bare := &browsingSource{fakeRebuildSource: destinationWith(t, map[string]BackupManifest{SystemBackupName + "/2026-11-30": {}}), files: []rclone.File{{Name: "virt.json"}}}
	check, err = CheckRebuild(context.Background(), bare, "nas", nil)
	require.NoError(t, err)
	assert.Nil(t, check.Modules)
	assert.Empty(t, bare.listed)
}

func boxWithVMs(t *testing.T) fakeRebuildSource {
	t.Helper()
	useMounts(t, map[string]int64{"/": 1000})

	return destinationWith(t, map[string]BackupManifest{
		SystemBackupName + "/2026-11-30": {Operations: []BackupOperation{
			{Source: etcCasaOS, Target: etcCasaOS, Destination: "binds/1", Directory: true},
			{Source: vmDefinitionsPath, Target: vmDefinitionsPath, Destination: "binds/7", Directory: true},
		}},
	})
}

func TestTheCheckNamesTheVMsOfTheNewestBoxBackup(t *testing.T) {
	moduleDirs(t)
	disk := filepath.Join(t.TempDir(), "aa11.qcow2")
	require.NoError(t, os.WriteFile(disk, nil, 0o600))
	index := fmt.Sprintf(`{"vms":[{"name":"bb22","title":"Windows 11","disks":[%q,"/nowhere/bb22.qcow2"]},{"name":"aa11","title":"Debian","disks":[%q]}]}`, disk, disk)
	source := &browsingSource{fakeRebuildSource: boxWithVMs(t), index: index}

	check, err := CheckRebuild(context.Background(), source, "nas", nil)
	require.NoError(t, err)
	assert.Equal(t, []RebuildCheckVM{{Title: "Debian", DisksFound: true}, {Title: "Windows 11"}}, check.VMs)
	assert.Equal(t, []string{SystemBackupName + "/2026-11-30/binds/7 index.json"}, source.copied)
}

func TestTheCheckSaysNothingOfVMsItCannotRead(t *testing.T) {
	moduleDirs(t)
	for _, source := range []*browsingSource{
		{fakeRebuildSource: boxWithVMs(t), copyErr: errors.New("not found")},
		{fakeRebuildSource: boxWithVMs(t), index: "not json"},
		{fakeRebuildSource: boxWithVMs(t), index: `{"vms":[]}`},
	} {
		check, err := CheckRebuild(context.Background(), source, "nas", nil)
		require.NoError(t, err)
		assert.Nil(t, check.VMs)
	}

	// the destination cannot be looked into
	check, err := CheckRebuild(context.Background(), boxWithVMs(t), "nas", nil)
	require.NoError(t, err)
	assert.Nil(t, check.VMs)
}

func TestABackupWithoutDefinitionsHasNoVMField(t *testing.T) {
	moduleDirs(t)
	source := &browsingSource{fakeRebuildSource: boxWithEtc(t), index: `{"vms":[{"name":"aa11","title":"Debian"}]}`}

	check, err := CheckRebuild(context.Background(), source, "nas", nil)
	require.NoError(t, err)
	assert.Nil(t, check.VMs)
	assert.Empty(t, source.copied)
	raw, err := stdjson.Marshal(check)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"vms"`)
}
