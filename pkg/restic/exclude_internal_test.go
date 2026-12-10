package restic

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/backupfilter"
)

// The folders the context leaves out go to restic as patterns: under the full path read
// for a backup, from the root of what is restored for a restore, never as globs.
func TestExcludedFoldersAreHandedToResticAsPatterns(t *testing.T) {
	f := &fake{replies: map[string]func() ([]byte, error){"snapshots": reply(held, nil), "ls": reply(lsOutput, nil)}}
	e := engineWith(t, f)
	ctx := backupfilter.With(context.Background(), []string{"cache", "Season [1]"})

	if err := e.CopyDirectory(ctx, "/DATA/AppData/jellyfin/config/", "nas", "blog/20261002/binds-1"); err != nil {
		t.Fatal(err)
	}
	backup := strings.Join(f.last(), " ")
	if !strings.Contains(backup, `--exclude /DATA/AppData/jellyfin/config/cache --exclude /DATA/AppData/jellyfin/config/Season \[1\] /DATA/AppData/jellyfin/config/`) {
		t.Fatalf("backup: %q", backup)
	}

	if err := e.RestoreDirectory(ctx, "nas", "blog/20261002/volume-data", "/new/place"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.last(), " "); got != `restore ccc:/vol/data --target /new/place --delete --exclude /cache --exclude /Season \[1\]` {
		t.Fatalf("restore: %q", got)
	}

	if err := e.CopyBack(ctx, "nas", "blog/20261002/volume-data", "docs", "/host/data/docs"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.last(), " "); got != `restore ccc:/vol/data/docs --target /host/data/docs --exclude /cache --exclude /Season \[1\]` {
		t.Fatalf("taking back: %q", got)
	}

	// and nothing is added when nothing is left out
	if err := e.RestoreDirectory(context.Background(), "nas", "blog/20261002/volume-data", "/new/place"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.last(), " "); strings.Contains(got, "--exclude") {
		t.Fatalf("got %q", got)
	}
}

// The router every backup goes through leaves out what the context says: were it not,
// every backup of a mount holding an excluded folder would be refused.
func TestTheRouterFiltersExcluded(t *testing.T) {
	if !backupfilter.Supported(NewRouter()) {
		t.Fatal("NewRouter must leave out the folders on the context")
	}
}

// CasaOS#284 with the real binary: folders left out inside a mount are not in the
// snapshot, the rest is, and a restore (a mirror, --delete) neither deletes them nor
// writes over them from a snapshot that holds them. Without the filter it does both.
func TestExcludedFoldersWithTheRealBinary(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic is not installed")
	}

	KeyDir = t.TempDir()
	CacheDir = filepath.Join(t.TempDir(), "cache")
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	repository := filepath.Join(t.TempDir(), "repo")
	e := &Engine{run: execRunner, repository: func(string) string { return repository }}
	ctx := context.Background()
	if _, err := e.Enable(ctx, "local", ""); err != nil {
		t.Fatal(err)
	}

	write := func(root string, files map[string]string) {
		t.Helper()
		for name, content := range files {
			full := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func(root, name string) string {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil {
			return "<missing>"
		}

		return string(data)
	}
	live := func() string {
		dir := t.TempDir()
		write(dir, map[string]string{
			"db/library.db": "changed", "new.txt": "added since",
			"cache/big": "live", "data/data/backups/old": "live", "log/x.log": "live",
		})

		return dir
	}

	source := t.TempDir()
	write(source, map[string]string{
		"db/library.db": "db", "data/keep": "keep", "cache2/y": "y",
		"cache/big": "stale", "data/data/backups/old": "stale", "log/x.log": "log", "Season [2020]/ep1": "ep",
	})
	excluded := backupfilter.With(ctx, []string{"cache", "data/data/backups", "log", "Season [2020]"})

	// a backup taken before anything was left out, and one taken since
	if err := e.CopyDirectory(ctx, source, "local", "jellyfin/20261001/binds-1"); err != nil {
		t.Fatal(err)
	}
	if err := e.CopyDirectory(excluded, source, "local", "jellyfin/20261002/binds-1"); err != nil {
		t.Fatal(err)
	}

	// what the snapshot holds: restored into an empty folder, as it is
	held := t.TempDir()
	if err := e.RestoreDirectory(ctx, "local", "jellyfin/20261002/binds-1", held); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"db/library.db": "db", "data/keep": "keep", "cache2/y": "y",
		"cache/big": "<missing>", "data/data/backups/old": "<missing>", "log/x.log": "<missing>", "Season [2020]/ep1": "<missing>",
	} {
		if got := read(held, name); got != want {
			t.Fatalf("snapshot %s: want %q, got %q", name, want, got)
		}
	}
	for _, folder := range []string{"cache", "data/data/backups", "log", "Season [2020]"} {
		if _, err := os.Stat(filepath.Join(held, filepath.FromSlash(folder))); !os.IsNotExist(err) {
			t.Fatalf("the snapshot must not hold %s: %v", folder, err)
		}
	}

	for _, stamp := range []string{"20261001", "20261002"} {
		restored := live()
		if err := e.RestoreDirectory(excluded, "local", "jellyfin/"+stamp+"/binds-1", restored); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]string{
			"db/library.db": "db", "new.txt": "<missing>",
			"cache/big": "live", "data/data/backups/old": "live", "log/x.log": "live",
		} {
			if got := read(restored, name); got != want {
				t.Fatalf("restore of %s, %s: want %q, got %q", stamp, name, want, got)
			}
		}
	}

	// a protected folder whose parent the backup does not hold at all
	parentless := live()
	write(parentless, map[string]string{"fresh/keep/x": "live", "fresh/other": "added since"})
	if err := e.RestoreDirectory(backupfilter.With(ctx, []string{"fresh/keep"}), "local", "jellyfin/20261002/binds-1", parentless); err != nil {
		t.Fatal(err)
	}
	if got := read(parentless, "fresh/keep/x"); got != "live" {
		t.Fatalf("a protected folder under a parent the backup lacks must stay, got %q", got)
	}

	// a protected folder where the snapshot holds a file of that name above it
	fileSource := t.TempDir()
	write(fileSource, map[string]string{"db/library.db": "db", "fresh": "a file"})
	if err := e.CopyDirectory(ctx, fileSource, "local", "jellyfin/20261003/binds-1"); err != nil {
		t.Fatal(err)
	}
	overFile := live()
	write(overFile, map[string]string{"fresh/keep/x": "live"})
	if err := e.RestoreDirectory(backupfilter.With(ctx, []string{"fresh/keep"}), "local", "jellyfin/20261003/binds-1", overFile); err != nil {
		t.Fatal(err)
	}
	if got := read(overFile, "fresh/keep/x"); got != "live" || read(overFile, "db/library.db") != "db" {
		t.Fatalf("a file above a protected folder must not replace it: %q, db %q", got, read(overFile, "db/library.db"))
	}

	taken := live()
	if err := e.CopyBack(backupfilter.With(ctx, []string{"data/backups"}), "local", "jellyfin/20261001/binds-1", "data", filepath.Join(taken, "data")); err != nil {
		t.Fatal(err)
	}
	if got := read(taken, "data/data/backups/old"); got != "live" {
		t.Fatalf("taken back: the excluded folder must stay, got %q", got)
	}

	// the control: without the filter, the old backup writes over them, the new one deletes them
	for stamp, want := range map[string]string{"20261001": "stale", "20261002": "<missing>"} {
		control := live()
		if err := e.RestoreDirectory(ctx, "local", "jellyfin/"+stamp+"/binds-1", control); err != nil {
			t.Fatal(err)
		}
		if got := read(control, "cache/big"); got != want {
			t.Fatalf("control %s: want %q, got %q", stamp, want, got)
		}
	}
}
