package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func roomFor(t *testing.T, free, need, oldCopy int64) beforeUpdateRoom {
	t.Helper()

	entries := []BackupEntry{{Path: "/a"}, {Path: "/b"}}
	sizeOf := func(string) (int64, error) { return need / 2, nil }
	disk := func(string) (string, int64, int64, error) { return "/DATA", free, 1000, nil }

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
	if room := roomFor(t, 300, 190, 0); !room.Fits {
		t.Errorf("room = %+v, want it to fit", room)
	}
}

func TestACopyThatLeavesLessThanTenPercentDoesNot(t *testing.T) {
	room := roomFor(t, 300, 210, 0)
	if room.Fits || room.Disk != "/DATA" || room.Free != 300 || room.Keep != 100 {
		t.Errorf("room = %+v, want no room on /DATA, 300 free, 100 kept", room)
	}
}

// ReCasaOS/CasaOS#307: 36 GB free on a 1 TB disk, a 51.58 MB copy. A tenth of the disk (100 GB) refused it;
// what must stay free is 5 GiB at most, so it fits.
func TestABigDiskKeepsFiveGiBFreeNotATenth(t *testing.T) {
	const free, need, total = 36_000_000_000, 51_580_000, 1_000_000_000_000
	disk := func(string) (string, int64, int64, error) { return "/DATA", free, total, nil }
	room, err := checkBeforeUpdateRoom([]BackupEntry{{Path: "/a"}}, 0, func(string) (int64, error) { return need, nil }, disk)
	if err != nil {
		t.Fatal(err)
	}
	if !room.Fits || room.Keep != 5<<30 || room.Free != free || room.Disk != "/DATA" {
		t.Errorf("room = %+v, want it to fit, 5 GiB kept", room)
	}

	// the same disk with less than 5 GiB left after the copy: no room, the 5 GiB named
	room, err = checkBeforeUpdateRoom([]BackupEntry{{Path: "/a"}}, 0, func(string) (int64, error) { return need, nil },
		func(string) (string, int64, int64, error) { return "/DATA", 5 << 30, total, nil })
	if err != nil {
		t.Fatal(err)
	}
	if room.Fits || room.Keep != 5<<30 {
		t.Errorf("room = %+v, want no room, 5 GiB kept", room)
	}
}

// A disk of 50 GiB or less still keeps its tenth: the cap only lowers what a big disk keeps.
func TestASmallDiskStillKeepsATenth(t *testing.T) {
	disk := func(string) (string, int64, int64, error) { return "/DATA", 3 << 30, 32 << 30, nil }
	room, err := checkBeforeUpdateRoom([]BackupEntry{{Path: "/a"}}, 0, func(string) (int64, error) { return 1, nil }, disk)
	if err != nil {
		t.Fatal(err)
	}
	if room.Fits || room.Keep != (32<<30)/10 {
		t.Errorf("room = %+v, want no room, a tenth of 32 GiB kept", room)
	}
}

func TestADiskThatCannotBeReadIsAnError(t *testing.T) {
	disk := func(string) (string, int64, int64, error) { return "", 0, 0, os.ErrPermission }
	if _, err := checkBeforeUpdateRoom([]BackupEntry{{Path: "/a"}}, 0, func(string) (int64, error) { return 1, nil }, disk); !errors.Is(err, os.ErrPermission) {
		t.Errorf("err = %v, want the disk's", err)
	}
}

func TestTheOldCopyCountsAsFreed(t *testing.T) {
	if room := roomFor(t, 150, 190, 150); !room.Fits || !room.DropOldFirst {
		t.Errorf("room = %+v, want it to fit once the old copy is dropped first", room)
	}
}

func TestRoomWithoutTheOldCopyKeepsIt(t *testing.T) {
	if room := roomFor(t, 300, 190, 150); !room.Fits || room.DropOldFirst {
		t.Errorf("room = %+v, want it to fit with the old copy kept", room)
	}
}

func TestASizeThatCannotBeReadIsAnError(t *testing.T) {
	sizeOf := func(string) (int64, error) { return 0, errors.New("denied") }
	disk := func(string) (string, int64, int64, error) { return "/DATA", 300, 1000, nil }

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

	if n, err := dirSize(context.Background(), dir); err != nil || n != 100 {
		t.Errorf("dirSize = %d, %v, want 100", n, err)
	}
	if n, err := dirSize(context.Background(), filepath.Join(dir, "nope")); err != nil || n != 0 {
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

func TestAFileThatVanishesDuringTheWalkOnlyLeavesItOut(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(dir, n), make([]byte, 100), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	beforeStat = func(p string) {
		if filepath.Base(p) == "a" {
			os.Remove(filepath.Join(dir, "b"))
		}
	}
	defer func() { beforeStat = func(string) {} }()

	if n, err := dirSize(context.Background(), dir); err != nil || n != 100 {
		t.Errorf("dirSize = %d, %v, want 100", n, err)
	}
}

func TestDiskOfNamesAMountPoint(t *testing.T) {
	dir := t.TempDir()

	name, _, _, err := diskOf(filepath.Join(dir, "x"))
	if err != nil {
		t.Fatal(err)
	}
	if name != "/" && !strings.HasPrefix(dir+"/", name+"/") {
		t.Errorf("name = %q, want a folder holding %q", name, dir)
	}
	if parent := filepath.Dir(name); parent != name {
		var a, b unix.Stat_t
		if unix.Stat(name, &a) != nil || unix.Stat(parent, &b) != nil || a.Dev == b.Dev {
			t.Errorf("%q is not a mount point", name)
		}
	}
}
