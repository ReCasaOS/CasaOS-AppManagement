package rclone

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/backupfilter"
)

// CasaOS#284 with the release's daemon: folders left out inside a mount are not copied,
// the rest is, and neither a restore nor taking a path back deletes or writes over them,
// even from a copy that holds them. Without the filter the same restore does both.
func TestExcludedFoldersWithRealRclone(t *testing.T) {
	backups := t.TempDir()
	client, ctx := realDaemon(t, "[casaos-backup-local]\ntype = alias\nremote = "+backups+"\n")
	fastPolling(t)

	write := func(root string, files map[string]string) {
		t.Helper()
		for name, content := range files {
			full := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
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

	source := t.TempDir()
	write(source, map[string]string{
		"db/library.db": "db", "data/keep": "keep", "cache2/y": "y",
		"cache/big": "cache", "data/data/backups/old": "old", "log/x.log": "log", "Season [2020]/ep1": "ep",
	})
	excluded := backupfilter.With(ctx, []string{"cache", "data/data/backups", "log", "Season [2020]"})
	remote := "jellyfin/s1/binds/1"
	copied := filepath.Join(backups, filepath.FromSlash(remote))

	if err := client.CopyDirectory(excluded, source, "local", remote); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"db/library.db": "db", "data/keep": "keep", "cache2/y": "y",
		"cache/big": "<missing>", "data/data/backups/old": "<missing>", "log/x.log": "<missing>", "Season [2020]/ep1": "<missing>",
	} {
		if got := read(copied, name); got != want {
			t.Fatalf("copy %s: want %q, got %q", name, want, got)
		}
	}

	// an older copy that holds the excluded folders
	write(copied, map[string]string{"cache/big": "stale", "data/data/backups/old": "stale"})
	live := func() string {
		dir := t.TempDir()
		write(dir, map[string]string{
			"db/library.db": "changed", "new.txt": "added since",
			"cache/big": "live", "data/data/backups/old": "live", "log/x.log": "live",
		})

		return dir
	}

	restored := live()
	if err := client.RestoreDirectory(excluded, "local", remote, restored); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"db/library.db": "db", "new.txt": "<missing>",
		"cache/big": "live", "data/data/backups/old": "live", "log/x.log": "live",
	} {
		if got := read(restored, name); got != want {
			t.Fatalf("restore %s: want %q, got %q", name, want, got)
		}
	}

	// a protected folder whose parent the copy does not hold at all
	parentless := live()
	write(parentless, map[string]string{"fresh/keep/x": "live", "fresh/other": "added since"})
	if err := client.RestoreDirectory(backupfilter.With(ctx, []string{"fresh/keep"}), "local", remote, parentless); err != nil {
		t.Fatal(err)
	}
	if got := read(parentless, "fresh/keep/x"); got != "live" {
		t.Fatalf("a protected folder under a parent the copy lacks must stay, got %q", got)
	}

	taken := live()
	if err := client.CopyBack(backupfilter.With(ctx, []string{"data/backups"}), "local", remote, "data", filepath.Join(taken, "data")); err != nil {
		t.Fatal(err)
	}
	if got := read(taken, "data/data/backups/old"); got != "live" {
		t.Fatalf("taken back: the excluded folder must stay, got %q", got)
	}

	// the control: without the filter, the restore writes over them and deletes the log
	control := live()
	if err := client.RestoreDirectory(ctx, "local", remote, control); err != nil {
		t.Fatal(err)
	}
	if read(control, "cache/big") != "stale" || read(control, "log/x.log") != "<missing>" {
		t.Fatalf("the control should have been mirrored: %q %q", read(control, "cache/big"), read(control, "log/x.log"))
	}
}
