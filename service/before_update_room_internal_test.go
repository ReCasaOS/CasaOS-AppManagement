package service

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func roomFor(t *testing.T, free, need, oldCopy int64) beforeUpdateRoom {
	t.Helper()

	entries := []BackupEntry{{Path: "/a"}, {Path: "/b"}}
	sizeOf := func(string) (int64, error) { return need / 2, nil }
	disk := func(string) (string, int64, int64, error) { return "dev1", free, 1000, nil }

	room, err := checkBeforeUpdateRoom(entries, oldCopy, sizeOf, disk)
	if err != nil {
		t.Fatal(err)
	}
	if room.Need != need {
		t.Errorf("Need = %d, want %d", room.Need, need)
	}

	return room
}

func TestACopyThatLeavesTenPercentFits(t *testing.T) {
	if room := roomFor(t, 300, 190, 0); !room.Fits || len(room.Short) != 0 {
		t.Errorf("room = %+v, want it to fit", room)
	}
}

func TestACopyThatLeavesLessThanTenPercentDoesNot(t *testing.T) {
	room := roomFor(t, 300, 210, 0)
	if room.Fits || !reflect.DeepEqual(room.Short, []string{"dev1"}) {
		t.Errorf("room = %+v, want no room, short on dev1", room)
	}
}

func TestTheOldCopyCountsAsFreed(t *testing.T) {
	if room := roomFor(t, 150, 190, 150); !room.Fits {
		t.Errorf("room = %+v, want it to fit", room)
	}
}

func TestASizeThatCannotBeReadIsAnError(t *testing.T) {
	sizeOf := func(string) (int64, error) { return 0, errors.New("denied") }
	disk := func(string) (string, int64, int64, error) { return "dev1", 300, 1000, nil }

	if _, err := checkBeforeUpdateRoom([]BackupEntry{{Path: "/a"}}, 0, sizeOf, disk); err == nil {
		t.Error("want an error")
	}
}

func TestDirSizeCountsFilesNotLinksAndAMissingPathIsZero(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "f"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	if n, err := dirSize(dir); err != nil || n != 100 {
		t.Errorf("dirSize = %d, %v, want 100", n, err)
	}
	if n, err := dirSize(filepath.Join(dir, "nope")); err != nil || n != 0 {
		t.Errorf("missing dirSize = %d, %v, want 0", n, err)
	}
}

func TestDiskOfAFolderThatDoesNotExistYetUsesItsParent(t *testing.T) {
	dir := t.TempDir()

	want, _, _, err := diskOf(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, _, total, err := diskOf(filepath.Join(dir, "a", "b"))
	if err != nil || got != want || total <= 0 {
		t.Errorf("diskOf = %q, %d, %v, want %q", got, total, err, want)
	}
}
