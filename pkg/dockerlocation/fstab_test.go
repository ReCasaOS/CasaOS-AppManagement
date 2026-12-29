package dockerlocation

import (
	"context"
	"os"
	"strings"
	"testing"
)

// drive mounts a disk at /mnt/ssd that fstab does not name, and answers
// findmnt for it.
func drive(t *testing.T, m *Mover, findmnt string) {
	t.Helper()
	os.MkdirAll(m.path("/mnt/ssd/apps"), 0o755)
	writeMountinfo(t, m,
		"33 1 259:2 / / rw - ext4 /dev/nvme0n1p2 rw",
		"50 33 8:17 / /mnt/ssd rw - ext4 /dev/sdb1 rw")
	run := m.Run
	m.Run = func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "findmnt" {
			return findmnt, nil
		}
		return run(ctx, name, args...)
	}
}

func fstab(m *Mover) string {
	b, _ := os.ReadFile(m.path("/etc/fstab"))
	return string(b)
}

func TestFstabEntry(t *testing.T) {
	for out, want := range map[string]string{
		"abc ext4 /\n":     "UUID=abc /mnt/ssd ext4 defaults,nofail 0 0",
		"abc btrfs /@data": "UUID=abc /mnt/ssd btrfs defaults,nofail,subvol=/@data 0 0",
		"abc ext4 /folder": "", // a bind mount
		"ext4 /":           "", // no UUID
		"":                 "",
	} {
		m := host(t)
		drive(t, m, out)
		got, err := m.fstabEntry(context.Background(), "/mnt/ssd")
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v", out, got, err)
		}
		c := m.CheckTarget(context.Background(), "/mnt/ssd/apps")
		if c.OK != (want != "") {
			t.Errorf("%q: %+v", out, c)
		}
	}
}

func TestSwitchWritesFstabAndUndoTakesItBack(t *testing.T) {
	m := host(t)
	drive(t, m, "abc ext4 /\n")
	before := fstab(m)
	os.MkdirAll(m.path("/mnt/ssd/apps/docker"), 0o711)

	undo, err := m.switchMounts(context.Background(), "", "/mnt/ssd/apps")
	if err != nil {
		t.Fatal(err)
	}
	if got := fstab(m); got != before+fstabMark+"\nUUID=abc /mnt/ssd ext4 defaults,nofail 0 0\n" {
		t.Fatalf("fstab:\n%s", got)
	}
	if err := undo(); err != nil {
		t.Fatal(err)
	}
	if got := fstab(m); got != before {
		t.Errorf("after the undo:\n%s", got)
	}
}

func TestDropFstabEntriesKeepsTheRest(t *testing.T) {
	m := host(t)
	before := fstab(m)
	if _, err := m.addFstabEntry("UUID=abc /mnt/ssd ext4 defaults,nofail 0 0"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.path("/etc/fstab"), []byte(fstab(m)+"UUID=2 /srv ext4 defaults 0 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.dropFstabEntries(); err != nil {
		t.Fatal(err)
	}
	if got := fstab(m); got != before+"UUID=2 /srv ext4 defaults 0 2\n" || strings.Contains(got, "abc") {
		t.Errorf("fstab:\n%s", got)
	}
}
