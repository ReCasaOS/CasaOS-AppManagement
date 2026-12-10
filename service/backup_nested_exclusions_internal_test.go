package service

import (
	"context"
	stdjson "encoding/json"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/backupfilter"
)

// A folder excluded inside a mount is left out of that mount, and the rest of it is
// copied (CasaOS#284): only a folder the list names, or one inside it, is left out whole.
func TestAFolderExcludedInsideAMountIsFilteredNotTheMount(t *testing.T) {
	excluded := []string{
		"/DATA/AppData/jellyfin/config/cache",
		"/DATA/AppData/jellyfin/config/data/data/backups",
		"/DATA/AppData/jellyfin/config/log",
		"/DATA/Media",
		"/mnt/nas",
	}
	bind := func(p string) BackupEntry { return BackupEntry{Kind: BackupKindBind, Path: p, Target: p} }

	entries := withoutExcluded([]BackupEntry{
		bind("/DATA/AppData/jellyfin/config"),  // nested: filtered
		bind("/DATA/AppData/jellyfin/config/"), // the same, written with a slash
		bind("/DATA/AppData/jellyfin/config2"), // a neighbour whose name starts the same
		bind("/DATA/Media"),                    // the folder itself
		bind("/DATA/Media/films"),              // inside it
		bind("/mnt"),                           // holds /mnt/nas
		bind("/"),                              // holds everything
		{Kind: BackupKindVolume, Volume: "data", Target: "/v"},
		{Kind: BackupKindBind, Path: "/dev/dri", Target: "/dri", Skip: "kernel interface"},
	}, excluded)

	jellyfin := []string{"cache", "data/data/backups", "log"}
	want := []struct {
		skip    string
		exclude []string
	}{
		{"", jellyfin},
		{"", jellyfin},
		{"", nil},
		{backupExclusionSkip, nil},
		{backupExclusionSkip, nil},
		{"", []string{"nas"}},
		{"", []string{"DATA/AppData/jellyfin/config/cache", "DATA/AppData/jellyfin/config/data/data/backups", "DATA/AppData/jellyfin/config/log", "DATA/Media", "mnt/nas"}},
		{"", nil},
		{"kernel interface", nil},
	}
	for i, w := range want {
		if entries[i].Skip != w.skip || !slices.Equal(entries[i].Exclude, w.exclude) {
			t.Fatalf("%s: want skip %q exclude %q, got %q %q", entries[i].Path, w.skip, w.exclude, entries[i].Skip, entries[i].Exclude)
		}
	}

	// and the plan carries the list to the copy, and into the manifest
	manifest := PlanBackup("jellyfin", entries[:1], nil)
	if len(manifest.Operations) != 1 || !slices.Equal(manifest.Operations[0].Exclude, jellyfin) {
		t.Fatalf("the operation carries what it leaves out: %+v", manifest.Operations)
	}
}

// filteringCopier is a copier whose engine leaves out what the context says.
type filteringCopier struct {
	fakeCopier
	filters [][]string
}

func (f *filteringCopier) FiltersExcluded() bool { return true }

func (f *filteringCopier) CopyDirectory(ctx context.Context, source, name, destination string) error {
	f.filters = append(f.filters, backupfilter.From(ctx))

	return f.fakeCopier.CopyDirectory(ctx, source, name, destination)
}

// The copy is handed the folders to leave out, they are not counted in what was read,
// and an engine that cannot leave them out copies nothing of the folder.
func TestACopyLeavesOutTheFoldersInsideItsMount(t *testing.T) {
	dir := t.TempDir()
	for file, size := range map[string]int{"db/library.db": 10, "cache/big": 1000, "data/data/backups/old": 500, "data/keep": 5, "cache2/x": 1} {
		full := filepath.Join(dir, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	operation := BackupOperation{Kind: BackupKindBind, Source: filepath.ToSlash(dir), Directory: true, Destination: "binds/1", Exclude: []string{"cache", "data/data/backups"}}

	copier := &filteringCopier{}
	manifest := BackupManifest{Operations: []BackupOperation{operation}}
	if err := copyPlan(context.Background(), &manifest, copier, "offsite", "jellyfin/stamp"); err != nil {
		t.Fatal(err)
	}
	if len(copier.filters) != 1 || !slices.Equal(copier.filters[0], operation.Exclude) {
		t.Fatalf("the engine is told what to leave out: %q", copier.filters)
	}
	if manifest.Bytes != 16 || manifest.Operations[0].Empty {
		t.Fatalf("what was left out is not counted: %d bytes, empty %v", manifest.Bytes, manifest.Operations[0].Empty)
	}

	// an engine that cannot leave them out copies nothing of it
	plain := &fakeCopier{}
	manifest = BackupManifest{Operations: []BackupOperation{operation}}
	err := copyPlan(context.Background(), &manifest, plain, "offsite", "jellyfin/stamp")
	if err == nil || len(plain.calls) != 0 {
		t.Fatalf("want a refusal and no copy, got %v %+v", err, plain.calls)
	}
	// the wrapper of a run says what its engine says
	if !backupfilter.Supported(newTrackedCopier(copier, "offsite", "jellyfin", "s")) || backupfilter.Supported(newTrackedCopier(plain, "offsite", "jellyfin", "s")) {
		t.Fatal("trackedCopier must pass on its engine's answer")
	}
}

// filteringRestorer is a restorer whose engine leaves alone what the context says.
type filteringRestorer struct {
	*fakeRestorer
	filters [][]string
}

func (f *filteringRestorer) FiltersExcluded() bool { return true }

func (f *filteringRestorer) RestoreDirectory(ctx context.Context, name, remotePath, hostPath string) error {
	f.filters = append(f.filters, backupfilter.From(ctx))

	return f.fakeRestorer.RestoreDirectory(ctx, name, remotePath, hostPath)
}

// A restore of a mount that holds an excluded folder puts the mount back and leaves the
// folder alone: what is left out now, and what the backup left out. A manifest's list is
// read from the destination: only plain paths under the folder count.
func TestARestoreLeavesAloneTheFoldersExcludedInsideItsMount(t *testing.T) {
	logInTempDir(t)
	exclusionsInTempDir(t)

	app, dir := appWithOneBindAndOneVolume(t)
	plain, manifest := backupOf(t, app)
	for i, operation := range manifest.Operations {
		if operation.Kind == BackupKindBind {
			// what the backup left out, with what nobody wrote by hand
			manifest.Operations[i].Exclude = []string{"log", "../etc", "/etc", "a/../b", "."}
		}
	}
	raw, err := stdjson.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	plain.files[path.Join(RootFor(app.Name, restoreStamp), ManifestFileName)] = raw
	if err := SetBackupExclusions([]string{dir + "/config/cache"}); err != nil {
		t.Fatal(err)
	}

	restorer := &filteringRestorer{fakeRestorer: plain}
	_, err = RestoreBackup(context.Background(), app, &fakeBackupDocker{mountpoints: demoMountpoints()}, restorer, noInstall, RestoreOptions{
		Destination: "offsite", App: "demo", Stamp: restoreStamp, Containers: running("c1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(restorer.restored) != 2 {
		t.Fatalf("the mount and the volume come back: %+v", restorer.restored)
	}
	got := map[string][]string{}
	for i, call := range restorer.restored {
		got[call.host] = restorer.filters[i]
	}
	if !slices.Equal(got[dir+"/config"], []string{"cache", "log"}) || len(got[demoVolumePath]) != 0 {
		t.Fatalf("the mount is restored leaving alone what is left out, the volume as it is: %q", got)
	}

	// an engine that cannot leave them alone writes nothing there
	plain.restored = nil
	_, err = RestoreBackup(context.Background(), app, &fakeBackupDocker{mountpoints: demoMountpoints()}, plain, noInstall, RestoreOptions{
		Destination: "offsite", App: "demo", Stamp: restoreStamp, Containers: running("c1"),
	})
	if err == nil || slices.ContainsFunc(plain.restored, func(c restoredCall) bool { return c.host == dir+"/config" }) {
		t.Fatalf("want a refusal and the mount untouched, got %v %+v", err, plain.restored)
	}
}

// filteringBrowsable is a restorer that takes paths back, leaving alone what the context says.
type filteringBrowsable struct {
	*browsableRestorer
	filters [][]string
}

func (f *filteringBrowsable) FiltersExcluded() bool { return true }

func (f *filteringBrowsable) CopyBack(ctx context.Context, name, remotePath, sub, hostPath string) error {
	f.filters = append(f.filters, backupfilter.From(ctx))

	return f.browsableRestorer.CopyBack(ctx, name, remotePath, sub, hostPath)
}

// Taking a path back: one inside an excluded folder is said, not written; one that holds
// an excluded folder is taken back without it.
func TestTakingAPathBackLeavesAloneAnExcludedFolder(t *testing.T) {
	exclusionsInTempDir(t)
	browsable, app, dir, manifest := browsableBackup(t)
	if err := SetBackupExclusions([]string{dir + "/config/data/cache"}); err != nil {
		t.Fatal(err)
	}
	var config BackupOperation
	for _, operation := range manifest.Operations {
		if operation.Kind == BackupKindBind {
			config = operation
		}
	}

	restorer := &filteringBrowsable{browsableRestorer: browsable}
	report, err := RestoreBackup(context.Background(), app, &fakeBackupDocker{mountpoints: demoMountpoints()}, restorer, noInstall, RestoreOptions{
		Destination: "offsite", App: "demo", Stamp: restoreStamp, Containers: running("c1"),
		Paths: []string{config.Destination + "/data/cache/x", config.Destination + "/data", config.Destination},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Missing) != 1 || len(restorer.taken) != 2 {
		t.Fatalf("the path inside is said, the two others taken back: %+v %+v", report.Missing, restorer.taken)
	}
	if !slices.Equal(restorer.filters[0], []string{"cache"}) || !slices.Equal(restorer.filters[1], []string{"data/cache"}) {
		t.Fatalf("each without the excluded folder, seen from where it goes: %q", restorer.filters)
	}
}

// A backup that copied none of the app's data says so, and does not count for retention;
// an app with no data to copy, and a backup that holds some, are plain successes.
func TestABackupThatHoldsNoDataIsNotAPlainSuccess(t *testing.T) {
	compose := BackupOperation{Kind: BackupKindCompose, Source: "/a/docker-compose.yml"}
	leftOut := BackupEntry{Kind: BackupKindBind, Path: "/DATA/AppData/jellyfin/config", Skip: backupExclusionSkip}
	socket := BackupEntry{Kind: BackupKindBind, Path: "/var/run/docker.sock", Skip: "the Docker socket"}

	hollow := BackupManifest{Operations: []BackupOperation{compose}, Skipped: []BackupEntry{leftOut, socket}}
	if why := hollow.hollow(); !strings.Contains(why, backupExclusionSkip) {
		t.Fatalf("want the reason, got %q", why)
	}
	for name, m := range map[string]BackupManifest{
		"holds data":  {Operations: []BackupOperation{compose, {Kind: BackupKindBind, Source: "/x"}}, Skipped: []BackupEntry{leftOut}},
		"no data":     {Operations: []BackupOperation{compose}, Skipped: []BackupEntry{socket}},
		"only a file": {Operations: []BackupOperation{compose}},
	} {
		if why := m.hollow(); why != "" {
			t.Fatalf("%s: want no warning, got %q", name, why)
		}
	}

	var written BackupRunRecord
	write := func(r BackupRunRecord) error { written = r; return nil }
	finishBackupRecordWith(&BackupRunRecord{App: "jellyfin"}, hollow, nil, write)
	if written.Warning == "" || written.Error != "" {
		t.Fatalf("a finished run with the warning: %+v", written)
	}
	finishBackupRecordWith(&BackupRunRecord{App: "jellyfin", Restore: true}, hollow, nil, write)
	if written.Warning != "" {
		t.Fatalf("a restore is not warned of: %+v", written)
	}

	// and the retention leaves the older backups alone after it
	schedulerInTempDir(t)
	runner := &hollowRunner{fakeRunner: fakeRunner{present: []string{"2026-01-01T03-00-00Z", "2026-01-02T03-00-00Z", "2026-01-03T03-00-00Z"}}, manifest: hollow}
	schedule := BackupSchedule{App: "jellyfin", Destination: "offsite", Keep: 1}
	record := runScheduled(context.Background(), time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC), schedule, runner)
	if record.Warning == "" || len(runner.purged) != 0 {
		t.Fatalf("warned, and nothing purged: %+v %q", record, runner.purged)
	}
}

type hollowRunner struct {
	fakeRunner
	manifest BackupManifest
}

func (h *hollowRunner) Run(_ context.Context, schedule BackupSchedule, stamp string) (BackupManifest, error) {
	h.ran = append(h.ran, schedule.App+"@"+stamp)

	return h.manifest, nil
}

// Patterns are names, never globs.
func TestAFolderNameIsNotReadAsAPattern(t *testing.T) {
	if got := backupfilter.Escape(`Season [2020]/a*b?{c}\d`); got != `Season \[2020\]/a\*b\?\{c\}\\d` {
		t.Fatalf("got %s", got)
	}
}

// filteringKeptRestorer is a filtering restorer with a repository that keeps empty folders.
type filteringKeptRestorer struct {
	filteringRestorer
	kept [][]string
}

func (k *filteringKeptRestorer) RestoreKeptFolder(ctx context.Context, _, _, _ string) (bool, error) {
	k.kept = append(k.kept, backupfilter.From(ctx))

	return true, nil
}

// A mount whose only files sat in excluded folders is marked empty by the copy; its
// restore, a mirror in a repository, leaves those folders alone too.
func TestAMountMarkedEmptyIsRestoredLeavingTheExcludedFoldersAlone(t *testing.T) {
	logInTempDir(t)
	exclusionsInTempDir(t)

	app, dir := appWithOneBindAndOneVolume(t)
	plain, manifest := backupOf(t, app)
	for i, operation := range manifest.Operations {
		if operation.Kind == BackupKindBind {
			manifest.Operations[i].Empty = true
			manifest.Operations[i].Exclude = []string{"cache"}
		}
	}
	raw, err := stdjson.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	plain.files[path.Join(RootFor(app.Name, restoreStamp), ManifestFileName)] = raw
	if err := SetBackupExclusions([]string{dir + "/config/cache"}); err != nil {
		t.Fatal(err)
	}

	restorer := &filteringKeptRestorer{filteringRestorer: filteringRestorer{fakeRestorer: plain}}
	_, err = RestoreBackup(context.Background(), app, &fakeBackupDocker{mountpoints: demoMountpoints()}, restorer, noInstall, RestoreOptions{
		Destination: "offsite", App: "demo", Stamp: restoreStamp, Containers: running("c1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(restorer.kept) != 1 || !slices.Equal(restorer.kept[0], []string{"cache"}) {
		t.Fatalf("the repository is told to leave the folder alone: %q", restorer.kept)
	}
}

// CodeRabbit on #135: a mount whose files all sat in excluded folders holds no data, and
// an anonymous volume is data left out; an empty mount with nothing excluded is still data.
func TestAMountEmptiedByItsExclusionsHoldsNoData(t *testing.T) {
	compose := BackupOperation{Kind: BackupKindCompose, Source: "/a/docker-compose.yml"}
	emptied := BackupOperation{Kind: BackupKindBind, Source: "/x", Directory: true, Empty: true, Exclude: []string{"cache"}}
	empty := BackupOperation{Kind: BackupKindBind, Source: "/y", Directory: true, Empty: true}
	anonymous := BackupEntry{Kind: BackupKindVolume, Target: "/data", Skip: volumeAnonymous}

	for name, m := range map[string]BackupManifest{
		"emptied by its exclusions": {Operations: []BackupOperation{compose, emptied}},
		"only an anonymous volume":  {Operations: []BackupOperation{compose}, Skipped: []BackupEntry{anonymous}},
	} {
		if m.hollow() == "" {
			t.Fatalf("%s: want a warning", name)
		}
	}
	for name, m := range map[string]BackupManifest{
		"an empty mount":      {Operations: []BackupOperation{compose, empty}},
		"emptied beside data": {Operations: []BackupOperation{compose, emptied, {Kind: BackupKindVolume, Source: "/v"}}},
	} {
		if why := m.hollow(); why != "" {
			t.Fatalf("%s: want no warning, got %q", name, why)
		}
	}
}

// A backup that holds no data is not one of the kept, whoever ran it, and is not deleted.
func TestRetentionDoesNotCountABackupThatHoldsNoData(t *testing.T) {
	schedulerInTempDir(t)
	BackupLogPath = filepath.Join(t.TempDir(), "runs.json")
	for _, r := range []BackupRunRecord{
		{App: "jellyfin", Destination: "offsite", Stamp: "s3", Warning: "none of the app's data"},
		{App: "jellyfin", Destination: "elsewhere", Stamp: "s2", Warning: "another destination"},
	} {
		if err := RecordBackupRun(r); err != nil {
			t.Fatal(err)
		}
	}

	runner := &fakeRunner{present: []string{"s1", "s2", "s3"}}
	ApplyRetention(context.Background(), "offsite", "jellyfin", 1, runner)
	if !slices.Equal(runner.purged, []string{"jellyfin/s1"}) {
		t.Fatalf("s2 is kept, s3 neither counted nor deleted: %q", runner.purged)
	}
}
