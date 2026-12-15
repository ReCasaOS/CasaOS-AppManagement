package rclone

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// driveBox puts localRoots under a temporary folder and answers findmnt from mounts, the
// longest target that holds the asked folder winning, as on a box.
func driveBox(t *testing.T, mounts ...mount) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root = filepath.ToSlash(root)
	oldRoots, oldFind := localRoots, findMount
	t.Cleanup(func() { localRoots, findMount = oldRoots, oldFind })
	localRoots = []string{root + "/media"}
	findMount = func(p string) (mount, error) {
		best := mount{Target: "/", Source: "/dev/sda1", FSType: "ext4", UUID: "system"}
		for _, m := range mounts {
			target := strings.ReplaceAll(m.Target, "ROOT", root)
			if (p == target || strings.HasPrefix(p, target+"/")) && len(target) > len(best.Target) {
				best = m
				best.Target = target
			}
		}

		return best, nil
	}
	if err := os.MkdirAll(root+"/media/usb", 0o755); err != nil {
		t.Fatal(err)
	}

	return root
}

func TestALocalFolderIsAPlainPathUnderTheDrivesPlaces(t *testing.T) {
	root := driveBox(t)
	if err := os.Symlink("/etc", root+"/media/etc"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "media/usb", root + "/media/usb/../../etc", "/etc/backups", root + "/media", root + "/mediax/b", root + "/media/etc/cron.d"} {
		if _, err := cleanLocalRoot(bad); err == nil {
			t.Errorf("%q was taken as a destination folder", bad)
		}
	}
	got, err := cleanLocalRoot(root + "/media/usb/backups/")
	if err != nil || got != root+"/media/usb/backups" {
		t.Fatalf("a folder not made yet, with a slash at its end: %q %v", got, err)
	}
}

func TestADestinationRemembersTheDriveItIsSavedOn(t *testing.T) {
	root := driveBox(t,
		mount{Target: "ROOT/media/usb", Source: "/dev/sdb1", FSType: "exfat", UUID: "A1B2"},
		mount{Target: "ROOT/media/old", Source: "/dev/sdc1", FSType: "vfat"},
		mount{Target: "ROOT/media/pool", Source: "tank/backups", FSType: "zfs"},
		mount{Target: "ROOT/media/bound", Source: "/dev/sda1[/srv]", FSType: "ext4", UUID: "system"},
	)
	for _, dir := range []string{"old", "pool", "bare", "bound"} {
		if err := os.MkdirAll(root+"/media/"+dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	folder, options, err := withDrive(root+"/media/usb/backups", map[string]string{"x": "y"})
	if err != nil || folder != root+"/media/usb/backups" || options[driveOption] != "uuid:A1B2" || options["x"] != "y" {
		t.Fatalf("on a drive with a UUID: %q %v %v", folder, options, err)
	}
	if _, options, err = withDrive(root+"/media/pool/box", nil); err != nil || options[driveOption] != "zfs:tank/backups" {
		t.Fatalf("on a dataset: %v %v", options, err)
	}
	if _, _, err = withDrive(root+"/media/old/b", nil); err == nil || !strings.Contains(err.Error(), "no UUID") {
		t.Fatalf("a device with no UUID is not one that can be told again: %v", err)
	}
	// an empty mount point is the system disk: the very place an unplugged drive leaves behind
	if _, _, err = withDrive(root+"/media/bare/b", nil); err == nil || !strings.Contains(err.Error(), "system disk") {
		t.Fatalf("the system disk was taken: %v", err)
	}
	if _, _, err = withDrive(root+"/media/bound/b", nil); err == nil || !strings.Contains(err.Error(), "system disk") {
		t.Fatalf("a folder of the system disk bound under /media was taken: %v", err)
	}
}

// localDestination answers the daemon's side of a destination "usb" at folder on drive, and
// free bytes when asked about room.
func localDestination(t *testing.T, folder, drive string, free int64) (*Client, *[]*http.Request) {
	return serverFor(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path + " " + r.FormValue("name") {
		case "/config/get casaos-backup-usb":
			_ = json.NewEncoder(w).Encode(map[string]string{"type": "alias", "remote": "casaos-backup-usb-raw:" + folder})
		case "/config/get casaos-backup-usb-raw":
			_ = json.NewEncoder(w).Encode(map[string]string{"type": "local", driveOption: drive})
		case "/config/get casaos-backup-nas":
			_ = json.NewEncoder(w).Encode(map[string]string{"type": "s3"})
		case "/operations/about ":
			_ = json.NewEncoder(w).Encode(map[string]int64{"free": free})
		default:
			t.Errorf("unexpected call %s %v", r.URL.Path, r.Form)
		}
	})
}

func TestNothingReachesAFolderWhoseDriveIsGone(t *testing.T) {
	root := driveBox(t, mount{Target: "ROOT/media/usb", Source: "/dev/sdb1", FSType: "ext4", UUID: "A1B2"})
	folder := root + "/media/usb/backups"

	client, _ := localDestination(t, folder, "uuid:A1B2", 50<<30)
	if err := client.DriveReady("usb", true); err != nil {
		t.Fatalf("its own drive, with room: %v", err)
	}

	// unplugged: the folder left behind is on the system disk
	client, _ = localDestination(t, root+"/media/gone/backups", "uuid:A1B2", 50<<30)
	err := client.DriveReady("usb", false)
	if err == nil || !strings.Contains(err.Error(), "is not mounted at") {
		t.Fatalf("an unplugged drive: %v", err)
	}

	// another drive at the same place
	client, _ = localDestination(t, folder, "uuid:C3D4", 50<<30)
	if err := client.DriveReady("usb", false); err == nil {
		t.Fatal("another drive mounted at the same folder was written to")
	}

	// saved before drives were remembered: used as before, said once in the log
	told := 0
	oldLog := logLegacy
	t.Cleanup(func() { logLegacy = oldLog; legacyTold.Clear() })
	logLegacy = func(string) { told++ }
	client, _ = localDestination(t, root+"/media/gone/backups", "", 50<<30)
	for range 3 {
		if err := client.DriveReady("usb", true); err != nil {
			t.Fatalf("a folder saved before drives were remembered: %v", err)
		}
	}
	if told != 1 {
		t.Fatalf("logged %d times, want once", told)
	}

	client, _ = localDestination(t, folder, "uuid:A1B2", 10<<20)
	if err := client.DriveReady("usb", false); err != nil {
		t.Fatalf("a full drive can still be read: %v", err)
	}
	if err := client.DriveReady("usb", true); err == nil || !strings.Contains(err.Error(), "10 MB left") {
		t.Fatalf("a full drive: %v", err)
	}
}

// An alias saved through the API straight to a folder, as the installer's check does, has no raw
// remote under it: asking for one failed every check, copy and purge of it (installer v0.5.305).
func TestAnAliasWithNoRawRemoteIsUsableAsBefore(t *testing.T) {
	driveBox(t)
	client, seen := serverFor(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path + " " + r.FormValue("name") {
		case "/config/get casaos-backup-smoke":
			_ = json.NewEncoder(w).Encode(map[string]string{"type": "alias", "remote": "/var/tmp/casaos-backup-smoke"})
		default:
			t.Errorf("unexpected call %s %v", r.URL.Path, r.Form)
		}
	})
	for _, writing := range []bool{false, true} {
		if err := client.DriveReady("smoke", writing); err != nil {
			t.Fatalf("writing %v: %v", writing, err)
		}
	}
	if backend, encrypted, err := client.DestinationBackend("smoke"); err != nil || backend != "alias" || encrypted {
		t.Fatalf("its backend: %q %v %v", backend, encrypted, err)
	}
	if len(*seen) != 3 {
		t.Fatalf("%d calls, want one config/get each", len(*seen))
	}
}

// A raw remote that cannot be read is an error, never a destination taken as ready.
func TestAnUnreadableRawRemoteIsNotReady(t *testing.T) {
	driveBox(t)
	client, _ := serverFor(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path + " " + r.FormValue("name") {
		case "/config/get casaos-backup-usb":
			_ = json.NewEncoder(w).Encode(map[string]string{"type": "alias", "remote": "casaos-backup-usb-raw:/media/usb/b"})
		default:
			http.Error(w, `{"error":"broken"}`, http.StatusInternalServerError)
		}
	})
	if err := client.DriveReady("usb", false); err == nil {
		t.Fatal("a raw remote rclone could not read was taken as ready")
	}
}

func TestADestinationElsewhereIsNotAskedAboutDrives(t *testing.T) {
	driveBox(t)
	findMount = func(string) (mount, error) { t.Fatal("findmnt was run for S3"); return mount{}, nil }
	client, seen := localDestination(t, "", "", 0)
	if err := client.DriveReady("nas", true); err != nil || len(*seen) != 1 {
		t.Fatalf("%v, %d calls", err, len(*seen))
	}
}

// CasaOS#352: a drive mounted with x-systemd.automount, findmnt's answer as reported on Debian 13.
const automounted = `{
  "filesystems": [
    {
      "target": "/DATA/Backups/QNAPHomesHDD",
      "source": "systemd-1",
      "fstype": "autofs",
      "uuid": null
    },
    {
      "target": "/DATA/Backups/QNAPHomesHDD",
      "source": "/dev/sdb1",
      "fstype": "ext4",
      "uuid": "<filesystem UUID redacted>"
    }
  ]
}`

func TestFindmntsAnswerIsTheDriveOnTop(t *testing.T) {
	got, err := topMount("/DATA/Backups/QNAPHomesHDD/nucbox", []byte(automounted))
	if err != nil || got.Source != "/dev/sdb1" || got.UUID != "<filesystem UUID redacted>" {
		t.Fatalf("an automounted drive is the one on top of autofs: %+v %v", got, err)
	}
	plain := `{"filesystems": [{"target": "/media/usb", "source": "/dev/sdc1", "fstype": "exfat", "uuid": "A1B2"}]}`
	if got, err = topMount("/media/usb", []byte(plain)); err != nil || got.UUID != "A1B2" {
		t.Fatalf("a drive mounted plainly: %+v %v", got, err)
	}
	idle := `{"filesystems": [{"target": "/media/usb", "source": "systemd-1", "fstype": "autofs", "uuid": null}]}`
	if got, err = topMount("/media/usb", []byte(idle)); err != nil || got.FSType != "autofs" {
		t.Fatalf("autofs alone: %+v %v", got, err)
	}
	for _, bad := range []string{`{"filesystems": []}`, `not json`} {
		if _, err := topMount("/media/usb", []byte(bad)); err == nil {
			t.Errorf("%s was read as a drive", bad)
		}
	}
}

func TestADriveNotAutomountedYetIsNotThere(t *testing.T) {
	root := driveBox(t, mount{Target: "ROOT/media/usb", Source: "systemd-1", FSType: "autofs"})
	folder := root + "/media/usb/backups"

	if _, _, err := withDrive(folder, nil); !errors.Is(err, errNotMounted) {
		t.Fatalf("a destination was saved on an autofs placeholder: %v", err)
	}
	client, calls := localDestination(t, folder, "uuid:A1B2", 50<<30)
	err := client.DriveReady("usb", true)
	if err == nil || !strings.Contains(err.Error(), "is not mounted at "+root+"/media/usb, so nothing was copied") {
		t.Fatalf("a drive not mounted yet was taken: %v", err)
	}
	for _, r := range *calls {
		if r.URL.Path == "/operations/about" {
			t.Fatal("the room of the disk under autofs was asked")
		}
	}
}
