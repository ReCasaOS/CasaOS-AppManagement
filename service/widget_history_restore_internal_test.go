package service

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func widgetHistoryEpochIn(t *testing.T) string {
	t.Helper()
	was := widgetHistoryRestoreEpoch
	widgetHistoryRestoreEpoch = filepath.Join(t.TempDir(), "stats", "widget-history-restore-epoch")
	t.Cleanup(func() { widgetHistoryRestoreEpoch = was })
	return widgetHistoryRestoreEpoch
}

func epochNow(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(widgetHistoryRestoreEpoch)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile("^[a-f0-9]{32}\n$").Match(body) {
		t.Fatal("invalid widget history epoch")
	}
	return string(body)
}

func TestWidgetHistoryEpochStartupAndRestore(t *testing.T) {
	file := widgetHistoryEpochIn(t)
	if err := InitWidgetHistoryRestore(); err != nil {
		t.Fatal(err)
	}
	original := epochNow(t)
	if err := InitWidgetHistoryRestore(); err != nil {
		t.Fatal(err)
	}
	if got := epochNow(t); got != original {
		t.Fatal("ordinary startup changed the epoch")
	}
	if err := invalidateWidgetHistory(); err != nil {
		t.Fatal(err)
	}
	if got := epochNow(t); got == original {
		t.Fatal("restore did not change the epoch")
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("epoch mode = %o", info.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Dir(file))
	if err != nil || len(entries) != 1 {
		t.Fatalf("unexpected files beside epoch: %v (%v)", entries, err)
	}
}

func TestWidgetHistoryEpochRejectsMalformedOrLinkedFiles(t *testing.T) {
	file := widgetHistoryEpochIn(t)
	if err := InitWidgetHistoryRestore(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("not an epoch"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := InitWidgetHistoryRestore(); err == nil {
		t.Fatal("malformed epoch accepted")
	}
	if err := invalidateWidgetHistory(); err != nil {
		t.Fatal(err)
	}
	epochNow(t)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "keep")
	if err := os.WriteFile(other, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, file); err != nil {
		t.Skipf("symlink not available: %v", err)
	}
	if err := invalidateWidgetHistory(); err == nil {
		t.Fatal("accepted a symlink")
	}
	fileHolds(t, other, "unchanged")
}

func TestWidgetHistoryExcludedFromSystemBackupAndRestore(t *testing.T) {
	was := systemDataRoot
	t.Cleanup(func() { systemDataRoot = was })
	for _, root := range []string{"/var/lib/casaos", "/srv/casa"} {
		systemDataRoot = root
		fs := boxFS(map[string][]systemChild{root: {{Name: "stats"}}}, nil)
		entries, err := SystemBackupInventory(fs)
		if err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{"stats", "stats/widget-history", "stats/widget-history/history.sqlite", "stats/widget-history-restore-epoch"} {
			target := path.Join(root, rel)
			if _, found := entryFor(entries, target); found || systemRestorable(target) {
				t.Fatalf("history can be backed up or restored: %s", target)
			}
		}
	}
}

func TestSystemBackupDoesNotChangeWidgetHistoryEpoch(t *testing.T) {
	logInTempDir(t)
	widgetHistoryEpochIn(t)
	if err := InitWidgetHistoryRestore(); err != nil {
		t.Fatal(err)
	}
	prior := epochNow(t)
	for _, hold := range []bool{false, true} {
		_, err := RunSystemBackup(context.Background(), &watchingCopier{}, &fakeUnits{}, SystemBackupOptions{
			Destination: "offsite", Stamp: restoreStamp, HoldStill: hold,
		})
		if err != nil || epochNow(t) != prior {
			t.Fatalf("ordinary backup changed the epoch or failed: %v", err)
		}
	}
}

// Watch the epoch at the actual copy boundary, when the core is stopped.
type widgetHistoryEpochRestorer struct {
	*fakeRestorer
	t     *testing.T
	units *fakeUnits
	prior string
	fail  bool
}

func (r widgetHistoryEpochRestorer) RestoreFile(ctx context.Context, dest, remote, host string) error {
	r.t.Helper()
	if epochNow(r.t) == r.prior || !slices.Contains(r.units.stopped, "casaos") || len(r.units.started) != 0 {
		r.t.Fatal("old epoch or running core at restore copy")
	}
	if r.fail {
		return errors.New("copy interrupted")
	}
	return r.fakeRestorer.RestoreFile(ctx, dest, remote, host)
}

func TestSystemRestoreChangesWidgetHistoryEpochBeforeCopy(t *testing.T) {
	for _, clone := range []bool{false, true} {
		t.Run(map[bool]string{false: "restore", true: "clone"}[clone], func(t *testing.T) {
			cloneBox(t)
			widgetHistoryEpochIn(t)
			if err := InitWidgetHistoryRestore(); err != nil {
				t.Fatal(err)
			}
			for _, fail := range []bool{false, true} {
				prior := epochNow(t)
				units := &fakeUnits{}
				restorer := widgetHistoryEpochRestorer{
					fakeRestorer: &fakeRestorer{files: boxBackupOfFiles(t)},
					t:            t, units: units, prior: prior, fail: fail,
				}
				_, err := restoreAsClone(restorer, units, clone)
				if (err != nil) != fail {
					t.Fatalf("restore error = %v, fail = %t", err, fail)
				}
				if epochNow(t) == prior || !slices.Contains(units.started, "casaos") {
					t.Fatal("the restore lost its invalidation or did not restart the core")
				}
			}
		})
	}
}

func TestSystemRestoreCannotCopyIfWidgetHistoryInvalidationFails(t *testing.T) {
	logInTempDir(t)
	file := widgetHistoryEpochIn(t)
	if err := os.Mkdir(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0o700); err != nil {
		t.Fatal(err)
	}
	restorer := &fakeRestorer{files: boxBackupOfFiles(t)}
	units := &fakeUnits{}
	_, err := RestoreSystemBackup(context.Background(), restorer, units, boxRestore)
	if err == nil || !strings.Contains(err.Error(), "invalidate widget history") || len(restorer.restored) != 0 {
		t.Fatalf("restore wrote files despite failing epoch invalidation: %v, %v", err, restorer.restored)
	}
	if !slices.Contains(units.started, "casaos") {
		t.Fatal("the core was not started again")
	}
}
