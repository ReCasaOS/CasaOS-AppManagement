package dockerlocation

import (
	"context"
	"errors"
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
		if name == "stat" {
			// /@data is a subvolume, anything else a plain folder
			if strings.Contains(findmnt, "/@data") {
				return "256\n", nil
			}
			return "257\n", nil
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
		"abc ext4 /\n":      "UUID=abc /mnt/ssd ext4 defaults,nofail 0 0",
		"abc btrfs /@data":  "UUID=abc /mnt/ssd btrfs defaults,nofail,subvol=/@data 0 0",
		"abc btrfs /":       "UUID=abc /mnt/ssd btrfs defaults,nofail,subvol=/ 0 0",
		"abc btrfs /folder": "", // a bind mount on btrfs
		"abc ext4 /folder":  "", // a bind mount
		"ext4 /":            "", // no UUID
		"":                  "",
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
	if got := fstab(m); got != before+fstabMark+"UUID=abc /mnt/ssd\nUUID=abc /mnt/ssd ext4 defaults,nofail 0 0\n" {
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
	if err := m.addFstabEntry("UUID=abc /mnt/ssd ext4 defaults,nofail 0 0"); err != nil {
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

// The drive's line stays as long as a mount unit does: a unit that would not
// stop is kept, and Docker must still wait for the drive at boot.
func TestFstabLineStaysWithAStuckMount(t *testing.T) {
	m := host(t)
	drive(t, m, "abc ext4 /\n")
	os.MkdirAll(m.path("/mnt/ssd/apps/docker"), 0o711)
	undo, err := m.switchMounts(context.Background(), "", "/mnt/ssd/apps")
	if err != nil {
		t.Fatal(err)
	}
	run := m.Run
	m.Run = func(ctx context.Context, name string, args ...string) (string, error) {
		if name == "systemctl" && args[0] == "stop" {
			return "", errors.New("target is busy")
		}
		return run(ctx, name, args...)
	}
	if err := undo(); err == nil {
		t.Fatal("undone over a busy mount")
	}
	if !strings.Contains(fstab(m), "UUID=abc") {
		t.Error("the undo took the line away")
	}
	_ = m.backToDefault(context.Background(), "/mnt/ssd/apps")
	if !strings.Contains(fstab(m), "UUID=abc") {
		t.Error("recovery took the line away")
	}
}

func TestDropFstabEntriesAfterAHandEdit(t *testing.T) {
	m := host(t)
	before := fstab(m)
	other := "UUID=2 /srv ext4 defaults 0 2\n"
	os.WriteFile(m.path("/etc/fstab"), []byte(before+fstabMark+"UUID=abc /mnt/ssd\n"+other), 0o644)
	if err := m.dropFstabEntries(); err != nil {
		t.Fatal(err)
	}
	if got := fstab(m); got != before+other {
		t.Errorf("fstab:\n%s", got)
	}
}

func TestCheckRefusesUnsafeAndMissingDrives(t *testing.T) {
	m := host(t)
	ctx := context.Background()
	drive(t, m, "abc ext4 /\n")
	os.MkdirAll(m.path("/media/My Disk/apps"), 0o755)
	os.Symlink(m.path("/media/My Disk/apps"), m.path("/DATA/link"))
	if c := m.CheckTarget(ctx, "/DATA/link"); c.OK || !strings.Contains(c.Reason, "letters") {
		t.Errorf("a link to a folder with a space: %+v", c)
	}

	os.MkdirAll(m.path("/mnt/gone/apps"), 0o755)
	os.WriteFile(m.path("/etc/fstab"), []byte(fstab(m)+"UUID=3 /mnt/gone ext4 defaults,nofail 0 2\n"), 0o644)
	if c := m.CheckTarget(ctx, "/mnt/gone/apps"); c.OK || !strings.Contains(c.Reason, "not mounted") {
		t.Errorf("an unmounted drive: %+v", c)
	}
}

func TestWriteFstabKeepsTheMode(t *testing.T) {
	m := host(t)
	for _, mode := range []os.FileMode{0o600, 0o664} {
		if err := os.Chmod(m.path("/etc/fstab"), mode); err != nil {
			t.Fatal(err)
		}
		if err := m.addFstabEntry("UUID=abc /mnt/ssd ext4 defaults,nofail 0 0"); err != nil {
			t.Fatal(err)
		}
		if st, err := os.Stat(m.path("/etc/fstab")); err != nil || st.Mode().Perm() != mode {
			t.Errorf("mode %v, want %v (%v)", st.Mode().Perm(), mode, err)
		}
	}
}
