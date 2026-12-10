package rclone

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
)

// Opt-in, as root in a throwaway privileged container: two ext4 images on loop devices play the
// USB drive and another drive, mounted in turn at /media/usb-280 (CasaOS#280).
func TestAnUnpluggedDriveIsNeverWrittenTo(t *testing.T) {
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
	usb := sh("truncate -s 2G " + dir + "/usb.img && mkfs.ext4 -q -F " + dir + "/usb.img && losetup -f --show " + dir + "/usb.img")
	other := sh("truncate -s 2G " + dir + "/other.img && mkfs.ext4 -q -F " + dir + "/other.img && losetup -f --show " + dir + "/other.img")
	t.Cleanup(func() { _ = exec.Command("sh", "-c", "umount /media/usb-280; losetup -d "+usb+" "+other).Run() })
	sh("mkdir -p /media/usb-280 && mount " + usb + " /media/usb-280")

	client := isolatedDaemon(t, dir)
	source := filepath.Join(dir, "app.conf")
	if err := os.WriteFile(source, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	backup := func() error {
		if err := client.DriveReady("usb", true); err != nil {
			return err
		}
		return client.CopyFile(context.Background(), source, "usb", "blog/2026-12-10T00-00-00Z/app.conf")
	}

	if err := client.CreateDestination("nowhere", LocalBackend, "/media/not-mounted/backups", nil); err == nil || !strings.Contains(err.Error(), "system disk") {
		t.Fatalf("a folder of the system disk was taken: %v", err)
	}
	if err := client.CreateDestination("usb", LocalBackend, "/media/usb-280/backups", nil); err != nil {
		t.Fatal(err)
	}
	if err := backup(); err != nil {
		t.Fatalf("on its own drive: %v", err)
	}
	if sh("cat /media/usb-280/backups/blog/2026-12-10T00-00-00Z/app.conf") != "kept" {
		t.Fatal("the copy is not on the drive")
	}
	space, err := client.CheckDestination("usb")
	if err != nil || space.Free == nil || *space.Free < MinDriveFree {
		t.Fatalf("the drive's room: %+v %v", space, err)
	}

	sh("umount /media/usb-280")
	if err := backup(); err == nil || !strings.Contains(err.Error(), "is not mounted at /media/usb-280/backups") {
		t.Fatalf("unplugged: %v", err)
	}
	if out := sh("ls -A /media/usb-280"); out != "" {
		t.Fatalf("written on the system disk: %s", out)
	}

	sh("mount " + other + " /media/usb-280")
	if err := backup(); err == nil {
		t.Fatal("another drive at the same folder was written to")
	}
	sh("umount /media/usb-280 && mount " + usb + " /media/usb-280")
	if err := backup(); err != nil {
		t.Fatalf("plugged in again: %v", err)
	}
}

// isolatedDaemon is a real rclone daemon of its own, on a socket and a config under dir.
func isolatedDaemon(t *testing.T, dir string) *Client {
	t.Helper()
	config := filepath.Join(dir, "rclone.conf")
	if err := os.WriteFile(config, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "rclone.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	command := exec.CommandContext(ctx, "rclone", "rcd", "--rc-addr", "unix://"+socket, "--rc-no-auth", "--config", config, "--log-level", "ERROR")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = command.Process.Kill(); _ = command.Wait() })
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	client := &Client{http: resty.New().SetTransport(transport).SetBaseURL("http://localhost").SetTimeout(30 * time.Second)}
	for client.call("/rc/noop", nil, nil) != nil {
		if ctx.Err() != nil {
			t.Fatal("the isolated rclone daemon did not become ready")
		}
		time.Sleep(20 * time.Millisecond)
	}

	return client
}
