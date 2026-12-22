package hostdev

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

// fake builds a dev and a sys tree in temp folders. Regular files stand for character devices;
// names in notChar stand for anything else (a block device).
type fake struct {
	t        *testing.T
	dev, sys string
	notChar  map[string]bool
}

func newFake(t *testing.T) *fake {
	return &fake{t: t, dev: t.TempDir(), sys: t.TempDir(), notChar: map[string]bool{}}
}

func (f *fake) node(rel string) string {
	f.t.Helper()
	p := filepath.Join(f.dev, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fake) link(rel, target string) {
	f.t.Helper()
	p := filepath.Join(f.dev, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		f.t.Skipf("no symlinks here: %v", err)
	}
}

// class adds /sys/<class>/<base> (class is "class/drm", "bus/media/devices"...), with a driver link unless driver is "", and a name file
// unless name is "".
func (f *fake) class(class, base, driver, name string) {
	f.t.Helper()
	dir := filepath.Join(f.sys, filepath.FromSlash(class), base)
	if err := os.MkdirAll(filepath.Join(dir, "device"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if driver != "" {
		target := filepath.Join(f.sys, "bus", "platform", "drivers", driver)
		if err := os.MkdirAll(target, 0o755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "device", "driver")); err != nil {
			f.t.Skipf("no symlinks here: %v", err)
		}
	}
	if name != "" {
		if err := os.WriteFile(filepath.Join(dir, "name"), []byte(name+"\n"), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
}

// busNode adds a node of a bus as the kernel lays it out: /sys/bus/<bus>/devices/<base> links to
// the node under its parent device, and only the parent has a driver link.
func (f *fake) busNode(bus, base, driver string) {
	f.t.Helper()
	parent := filepath.Join(f.sys, "devices", "platform", "codec")
	if err := os.MkdirAll(filepath.Join(parent, base), 0o755); err != nil {
		f.t.Fatal(err)
	}
	target := filepath.Join(f.sys, "bus", "platform", "drivers", driver)
	devices := filepath.Join(f.sys, "bus", bus, "devices")
	for _, dir := range []string{target, devices} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := os.Symlink(target, filepath.Join(parent, "driver")); err != nil {
		f.t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Symlink(filepath.Join(parent, base), filepath.Join(devices, base)); err != nil {
		f.t.Skipf("no symlinks here: %v", err)
	}
}

func (f *fake) host() Host {
	return Host{
		Dev: f.dev, Sys: f.sys,
		IsChar: func(p string) bool {
			fi, err := os.Stat(p)
			return err == nil && fi.Mode().IsRegular() && !f.notChar[filepath.Base(p)]
		},
		GID: func(string) (int, error) { return 44, nil },
		Group: func(gid int) string {
			if gid == 44 {
				return "video"
			}
			return ""
		},
	}
}

func paths(ds []Device) []string {
	out := []string{}
	for _, d := range ds {
		out = append(out, d.Path)
	}
	return out
}

func TestListEachKind(t *testing.T) {
	f := newFake(t)
	for _, n := range []string{"dri/renderD128", "dri/card0", "video0", "media0", "dma_heap/system",
		"rga", "mpp_service", "vpu_service", "hailo0", "apex_0", "aipu", "ttyUSB0", "ttyACM0"} {
		f.node(n)
	}
	f.class("class/drm", "renderD128", "panthor", "")
	f.class("class/video4linux", "video0", "mvx", "linlon-video")
	f.busNode("media", "media0", "mvx")
	f.class("class/hailo_chardev", "hailo0", "hailo", "")

	got := f.host().List()

	want := []string{"/dev/dri/renderD128", "/dev/dri/card0", "/dev/video0", "/dev/media0", "/dev/dma_heap/system",
		"/dev/rga", "/dev/mpp_service", "/dev/vpu_service", "/dev/hailo0", "/dev/apex_0", "/dev/aipu", "/dev/ttyUSB0", "/dev/ttyACM0"}
	if !reflect.DeepEqual(paths(got), want) {
		t.Fatalf("paths = %v, want %v", paths(got), want)
	}
	kinds := []string{"render", "card", "video", "media", "dma_heap", "hwaccel", "hwaccel", "hwaccel", "hwaccel", "hwaccel", "hwaccel", "serial", "serial"}
	for i, d := range got {
		if d.Kind != kinds[i] {
			t.Errorf("%s: kind %q, want %q", d.Path, d.Kind, kinds[i])
		}
		if d.GID != 44 || d.Group != "video" {
			t.Errorf("%s: gid %d group %q, want 44 video", d.Path, d.GID, d.Group)
		}
	}
	if got[0].Driver != "panthor" || got[0].Name != "" {
		t.Errorf("render: %+v, want driver panthor and no name", got[0])
	}
	if got[2].Driver != "mvx" || got[2].Name != "linlon-video" {
		t.Errorf("video: %+v, want driver mvx, name linlon-video", got[2])
	}
	if got[3].Driver != "mvx" || got[8].Driver != "hailo" {
		t.Errorf("media %+v, hailo %+v: want drivers mvx, hailo", got[3], got[8])
	}
}

func TestListNeverDisksMemoryOrOthers(t *testing.T) {
	f := newFake(t)
	for _, n := range []string{"sda", "sda1", "nvme0n1", "mapper/data", "md0", "loop0", "mem", "kmem", "port",
		"null", "tty0", "ttyS0", "snd/controlC0", "input/event0", "dri/by-path/x",
		"sg0", "nvme0", "ng0n1", "mtd0", "bsg/0", "kmsg"} {
		f.node(n)
	}
	if got := f.host().List(); len(got) != 0 {
		t.Fatalf("listed %v, want nothing", paths(got))
	}
}

func TestListOnlyCharacterDevices(t *testing.T) {
	f := newFake(t)
	f.node("video0")
	f.node("video1")
	f.notChar["video1"] = true
	if err := os.MkdirAll(filepath.Join(f.dev, "video2"), 0o755); err != nil { // a folder
		t.Fatal(err)
	}
	if got := paths(f.host().List()); !reflect.DeepEqual(got, []string{"/dev/video0"}) {
		t.Fatalf("paths = %v, want only /dev/video0", got)
	}
}

func TestListLinks(t *testing.T) {
	f := newFake(t)
	f.node("ttyUSB0")
	f.node("sda")
	f.node("video0")
	f.class("class/tty", "ttyUSB0", "ftdi_sio", "")
	f.link("serial/by-id/usb-FTDI_FT232R-if00-port0", "../../ttyUSB0")
	f.link("serial/by-id/usb-Disk-0", "../../sda")    // a disk behind a by-id link
	f.link("video9", filepath.Join(t.TempDir(), "x")) // out of the dev root, and dangling
	outside := filepath.Join(t.TempDir(), "video0")   // a name on the list, out of the dev root
	if err := os.WriteFile(outside, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f.link("video8", outside) // a regular file out of the dev root
	f.link("video-cam", "video0")
	if runtime.GOOS != "windows" { // no colon in a Windows name
		f.link("serial/by-id/usb-Espressif_JTAG_F4:12:FA-if00", "../../ttyUSB0") // no compose row can hold it
	}

	got := f.host().List()

	want := []string{"/dev/video-cam", "/dev/video0", "/dev/ttyUSB0", "/dev/serial/by-id/usb-FTDI_FT232R-if00-port0"}
	if !reflect.DeepEqual(paths(got), want) {
		t.Fatalf("paths = %v, want %v", paths(got), want)
	}
	if by := got[3]; by.Kind != "serial" || by.Driver != "ftdi_sio" {
		t.Errorf("by-id: %+v, want serial, ftdi_sio (the target's driver)", by)
	}
}

func TestListMissingSysfsAndGID(t *testing.T) {
	f := newFake(t)
	f.node("dri/renderD128")
	f.node("other")
	f.class("class/drm", "renderD128", "", "") // the class entry, no driver link
	f.link("video0", "other")                  // its target is no listed node: refused

	got := f.host().List()

	if len(got) != 1 || got[0].Path != "/dev/dri/renderD128" || got[0].Driver != "" {
		t.Fatalf("got %+v, want renderD128 with no driver", got)
	}

	// a node whose group cannot be read is listed with gid -1
	g := newFake(t)
	g.node("video0")
	h := g.host()
	h.GID = func(string) (int, error) { return -1, os.ErrPermission }
	if got := h.List(); len(got) != 1 || got[0].GID != -1 || got[0].Group != "" {
		t.Fatalf("got %+v, want gid -1 and no group", got)
	}
}

func TestListMissingRoots(t *testing.T) {
	h := Host{Dev: filepath.Join(t.TempDir(), "none"), Sys: filepath.Join(t.TempDir(), "none")}
	if got := h.List(); got != nil {
		t.Fatalf("got %+v, want nil", got)
	}
}
