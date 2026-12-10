package restic

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
)

// Opt-in, as root in a throwaway privileged container with rclone: the box's own daemon socket is
// taken. A drive unmounted while a backup copies to it (CasaOS#280).
func TestACopyStopsSoonAfterItsDriveIsUnmounted(t *testing.T) {
	if os.Getenv("CASAOS_DRIVE_INTEGRATION") != "1" {
		t.Skip("set CASAOS_DRIVE_INTEGRATION=1, as root in a throwaway privileged container with rclone")
	}
	sh := func(command string) string {
		t.Helper()
		out, err := exec.Command("sh", "-c", command).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", command, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	dir := t.TempDir()
	drive := sh("truncate -s 2G " + dir + "/usb.img && mkfs.ext4 -q -F " + dir + "/usb.img && losetup -f --show " + dir + "/usb.img")
	t.Cleanup(func() { _ = exec.Command("sh", "-c", "umount -l /media/usb-280; losetup -d "+drive).Run() })
	sh("mkdir -p /media/usb-280 /var/run/rclone && mount " + drive + " /media/usb-280")
	source := filepath.Join(dir, "app")
	sh("mkdir " + source + " && for i in $(seq 1 60); do head -c 200000 /dev/urandom > " + source + "/f$i; done")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	daemon := exec.CommandContext(ctx, "rclone", "rcd", "--rc-addr", "unix://"+rclone.SocketPath, "--rc-no-auth",
		"--config", filepath.Join(dir, "rclone.conf"), "--bwlimit", "400k", "--transfers", "1", "--log-level", "ERROR")
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Process.Kill(); _ = daemon.Wait() })
	router := NewRouter()
	for router.CreateDestination("usb", rclone.LocalBackend, "/media/usb-280/backups", nil) != nil {
		if ctx.Err() != nil {
			t.Fatal("the destination could not be saved")
		}
		time.Sleep(50 * time.Millisecond)
	}

	result := make(chan error, 1)
	go func() { result <- router.CopyDirectory(ctx, source, "usb", "app/2026-12-10T00-00-00Z") }()
	time.Sleep(4 * time.Second)
	sh("umount -l /media/usb-280")

	var err error
	select {
	case err = <-result:
	case <-time.After(20 * time.Second):
		t.Fatal("the copy went on after its drive was unmounted")
	}
	if err == nil || !strings.Contains(err.Error(), "is not mounted at /media/usb-280/backups") {
		t.Fatalf("the copy's error: %v", err)
	}
	stray := func() string { return sh("find /media/usb-280 -type f | wc -l") }
	landed := stray()
	time.Sleep(3 * time.Second)
	if again := stray(); again != landed {
		t.Fatalf("still written on the system disk after the copy stopped: %s then %s files", landed, again)
	}
	fmt.Printf("files on the system disk after the unmount: %s of 60 (none of them on the drive's side)\n", landed)
}
