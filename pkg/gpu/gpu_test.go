package gpu

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// addCard fabricates a PCI device folder; driver "" means no driver link.
func addCard(t *testing.T, sysPCI, name, class, vendor, device, driver string) {
	t.Helper()
	dir := filepath.Join(sysPCI, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for f, v := range map[string]string{"class": class, "vendor": vendor, "device": device} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if driver != "" {
		target := filepath.Join(sysPCI, "drivers", driver)
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "driver")); err != nil {
			t.Fatal(err)
		}
	}
}

func addNode(t *testing.T, devDRI, name string) string {
	t.Helper()
	if err := os.MkdirAll(devDRI, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(devDRI, name)
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func gid(n int) func(string) (int, error) { return func(string) (int, error) { return n, nil } }

func TestDetectIntel(t *testing.T) {
	pci, dri := t.TempDir(), t.TempDir()
	addCard(t, pci, "0000:00:02.0", "0x030000", "0x8086", "0x4680", "i915")
	node := addNode(t, dri, "renderD128")
	addNode(t, dri, "card0")

	h := Detect(pci, dri, "", gid(104))

	if want := []Card{{Vendor: "intel", Name: "Intel GPU (8086:4680)", Driver: "i915", Address: "0000:00:02.0"}}; !reflect.DeepEqual(h.Cards, want) {
		t.Errorf("Cards = %+v, want %+v", h.Cards, want)
	}
	if want := []RenderNode{{node, 104}}; !reflect.DeepEqual(h.RenderNodes, want) {
		t.Errorf("RenderNodes = %+v, want %+v", h.RenderNodes, want)
	}
	if !h.Usable() || h.Reason() != "" {
		t.Errorf("Usable = %v, Reason = %q", h.Usable(), h.Reason())
	}
}

func TestDetectSkipsNonDisplay(t *testing.T) {
	pci := t.TempDir()
	addCard(t, pci, "0000:00:1f.6", "0x020000", "0x8086", "0x15f9", "e1000e")
	if h := Detect(pci, t.TempDir(), "", gid(0)); len(h.Cards) != 0 {
		t.Errorf("Cards = %+v, want none", h.Cards)
	}
}

func TestReasonNoCard(t *testing.T) {
	if got := (Host{}).Reason(); got != "no_card" {
		t.Errorf("Reason = %q", got)
	}
}

func TestReasonNvidiaOnly(t *testing.T) {
	pci := t.TempDir()
	addCard(t, pci, "0000:01:00.0", "0x030200", "0x10de", "0x2204", "nvidia")
	h := Detect(pci, t.TempDir(), "", gid(0))
	h.NVIDIA = NvidiaNoDriver
	if got := h.Reason(); got != "nvidia_no_driver" {
		t.Errorf("Reason = %q", got)
	}
}

func TestReasonNvidiaOnlyUnprobed(t *testing.T) {
	nvidia := Card{Vendor: "nvidia"}
	for name, rn := range map[string][]RenderNode{"no render node": nil, "render node": {{"/dev/dri/renderD128", 104}}} {
		h := Host{Cards: []Card{nvidia}, RenderNodes: rn}
		if h.Usable() || h.Reason() != "nvidia_not_supported" {
			t.Errorf("%s: Usable = %v, Reason = %q", name, h.Usable(), h.Reason())
		}
	}
}

func TestUsableWithARenderNode(t *testing.T) {
	node := []RenderNode{{"/dev/dri/renderD128", 104}}
	nvidia, intel := Card{Vendor: "nvidia"}, Card{Vendor: "intel"}
	for name, tc := range map[string]struct {
		h      Host
		usable bool
		reason string
	}{
		"only NVIDIA cards, nvidia-drm render node": {Host{Cards: []Card{nvidia}, RenderNodes: node, NVIDIA: NvidiaNoDriver}, false, "nvidia_no_driver"},
		"only NVIDIA cards, ready":                  {Host{Cards: []Card{nvidia}, RenderNodes: node, NVIDIA: NvidiaReady}, true, ""},
		"Intel and a toolkit-less NVIDIA":           {Host{Cards: []Card{intel, nvidia}, RenderNodes: node, NVIDIA: NvidiaNoToolkit}, true, ""},
		"no PCI card at all (ARM board)":            {Host{RenderNodes: node}, true, ""},
		"Intel and NVIDIA":                          {Host{Cards: []Card{intel, nvidia}, RenderNodes: node}, true, ""},
		"no card, no render node, nvidia-smi only":  {Host{NVIDIA: NvidiaNoToolkit}, false, "nvidia_no_toolkit"},
	} {
		if tc.h.Usable() != tc.usable || tc.h.Reason() != tc.reason {
			t.Errorf("%s: Usable = %v, Reason = %q; want %v, %q", name, tc.h.Usable(), tc.h.Reason(), tc.usable, tc.reason)
		}
	}
}

func TestReasonNoRenderNode(t *testing.T) {
	pci := t.TempDir()
	addCard(t, pci, "0000:00:02.0", "0x030000", "0x8086", "0x4680", "")
	h := Detect(pci, t.TempDir(), "", gid(0))
	if h.Cards[0].Driver != "" {
		t.Errorf("Driver = %q, want empty", h.Cards[0].Driver)
	}
	if got := h.Reason(); got != "no_render_node" {
		t.Errorf("Reason = %q", got)
	}
}

func TestDetectMissingDirs(t *testing.T) {
	h := Detect("/nonexistent/pci", "/nonexistent/dri", "", gid(0))
	if !reflect.DeepEqual(h, Host{}) || h.Reason() != "no_card" {
		t.Errorf("Host = %+v, Reason = %q", h, h.Reason())
	}
}

func TestGIDUnreadable(t *testing.T) {
	dri := t.TempDir()
	node := addNode(t, dri, "renderD128")
	h := Detect(t.TempDir(), dri, "", func(string) (int, error) { return 0, errors.New("boom") })
	if want := []RenderNode{{node, -1}}; !reflect.DeepEqual(h.RenderNodes, want) {
		t.Errorf("RenderNodes = %+v, want %+v", h.RenderNodes, want)
	}
}

func TestNvidiaState(t *testing.T) {
	nv, intel := Host{Cards: []Card{{Vendor: "nvidia"}}}, Host{Cards: []Card{{Vendor: "intel"}}}
	boom := errors.New("boom")
	for name, tc := range map[string]struct {
		h          Host
		noSMI      bool // nvidia-smi absent from the PATH
		noCTK      bool
		smiErr     error
		runtimes   []string
		devices    []string
		dockerErr  error
		want       string
		wantProbed bool // SMI or Docker was called
	}{
		"no card, no nvidia-smi":        {h: intel, noSMI: true, want: NvidiaNone},
		"card, nvidia-smi absent":       {h: nv, noSMI: true, want: NvidiaNoDriver},
		"card, nvidia-smi fails":        {h: nv, smiErr: boom, want: NvidiaNoDriver, wantProbed: true},
		"no nvidia-ctk":                 {h: nv, noCTK: true, want: NvidiaNoToolkit, wantProbed: true},
		"runc only":                     {h: nv, runtimes: []string{"runc"}, want: NvidiaNotConfigured, wantProbed: true},
		"nvidia runtime":                {h: nv, runtimes: []string{"runc", "nvidia"}, want: NvidiaReady, wantProbed: true},
		"CDI device":                    {h: nv, runtimes: []string{"runc"}, devices: []string{"nvidia.com/gpu=all"}, want: NvidiaReady, wantProbed: true},
		"foreign device only":           {h: nv, runtimes: []string{"runc"}, devices: []string{"docker.com/gpu=webgpu"}, want: NvidiaNotConfigured, wantProbed: true},
		"no PCI card, nvidia-smi there": {h: Host{}, runtimes: []string{"nvidia"}, want: NvidiaReady, wantProbed: true},
		"docker fails":                  {h: nv, dockerErr: boom, want: NvidiaNotConfigured, wantProbed: true},
		"empty host, no nvidia-smi":     {h: Host{}, noSMI: true, want: NvidiaNone},
	} {
		probed := false
		p := Probes{
			LookPath: func(f string) (string, error) {
				if (f == "nvidia-smi" && tc.noSMI) || (f == "nvidia-ctk" && tc.noCTK) {
					return "", boom
				}
				return "/usr/bin/" + f, nil
			},
			SMI: func(context.Context) error { probed = true; return tc.smiErr },
			Docker: func(context.Context) ([]string, []string, error) {
				probed = true
				return tc.runtimes, tc.devices, tc.dockerErr
			},
		}
		if got := NvidiaState(context.Background(), tc.h, p); got != tc.want {
			t.Errorf("%s: state = %q, want %q", name, got, tc.want)
		}
		if probed != tc.wantProbed {
			t.Errorf("%s: probed = %v, want %v", name, probed, tc.wantProbed)
		}
	}
}

func TestHasCDIAll(t *testing.T) {
	for _, tc := range []struct {
		devices []string
		want    bool
	}{
		{[]string{"nvidia.com/gpu=all"}, true},
		{[]string{"docker.com/gpu=webgpu", "nvidia.com/gpu=0", "nvidia.com/gpu=all"}, true},
		{[]string{"nvidia.com/gpu=0"}, false},
		{[]string{"docker.com/gpu=webgpu"}, false},
		{nil, false},
	} {
		if got := HasCDIAll(tc.devices); got != tc.want {
			t.Errorf("HasCDIAll(%q) = %v, want %v", tc.devices, got, tc.want)
		}
	}
}

func reservedFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "gpu-reserved")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// addDRM gives a PCI card the render node its host driver makes under <card>/drm.
func addDRM(t *testing.T, sysPCI, card, node string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(sysPCI, card, "drm", node), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestReservedByFile(t *testing.T) {
	pci, dri := t.TempDir(), t.TempDir()
	addCard(t, pci, "0000:01:00.0", "0x030000", "0x1002", "0x744c", "amdgpu")
	addDRM(t, pci, "0000:01:00.0", "renderD128")
	addNode(t, dri, "renderD128")

	h := Detect(pci, dri, reservedFile(t, "\n 0000:01:00.0 \n"), gid(104))

	if len(h.Cards) != 0 || len(h.Reserved) != 1 || !h.Reserved[0].Reserved || h.Reserved[0].Address != "0000:01:00.0" {
		t.Fatalf("Cards = %+v, Reserved = %+v", h.Cards, h.Reserved)
	}
	if len(h.RenderNodes) != 0 || h.Usable() {
		t.Errorf("the reserved card's render node must not make the host usable: %+v", h.RenderNodes)
	}
}

func TestReservedByDriver(t *testing.T) {
	pci := t.TempDir()
	addCard(t, pci, "0000:01:00.0", "0x030000", "0x10de", "0x2204", "vfio-pci")
	h := Detect(pci, t.TempDir(), "", gid(0))
	if len(h.Cards) != 0 || len(h.Reserved) != 1 || h.Reserved[0].Driver != "vfio-pci" {
		t.Fatalf("Cards = %+v, Reserved = %+v", h.Cards, h.Reserved)
	}
	if h.HasNVIDIACard() {
		t.Error("a card bound to vfio-pci is not an NVIDIA card for the apps")
	}
}

func TestReservedFileMissingOrGarbage(t *testing.T) {
	for name, file := range map[string]string{
		"missing": filepath.Join(t.TempDir(), "nope"),
		"empty":   reservedFile(t, ""),
		"garbage": reservedFile(t, "\x00\xff not an address\n0000:99:00.0\n"),
		"folder":  t.TempDir(),
	} {
		pci := t.TempDir()
		addCard(t, pci, "0000:01:00.0", "0x030000", "0x8086", "0x4680", "i915")
		if h := Detect(pci, t.TempDir(), file, gid(0)); len(h.Cards) != 1 || len(h.Reserved) != 0 {
			t.Errorf("%s: Cards = %+v, Reserved = %+v", name, h.Cards, h.Reserved)
		}
	}
}

func TestOneNvidiaReservedOneIntel(t *testing.T) {
	pci, dri := t.TempDir(), t.TempDir()
	addCard(t, pci, "0000:00:02.0", "0x030000", "0x8086", "0x4680", "i915")
	addCard(t, pci, "0000:01:00.0", "0x030200", "0x10de", "0x2204", "vfio-pci")
	addNode(t, dri, "renderD128")

	h := Detect(pci, dri, "", gid(104))

	if len(h.Cards) != 1 || h.Cards[0].Vendor != "intel" || len(h.Reserved) != 1 {
		t.Fatalf("Cards = %+v, Reserved = %+v", h.Cards, h.Reserved)
	}
	if !h.DRIUsable() || h.Reason() != "" {
		t.Errorf("DRIUsable = %v, Reason = %q", h.DRIUsable(), h.Reason())
	}
}

func TestOnlyCardReserved(t *testing.T) {
	pci := t.TempDir()
	addCard(t, pci, "0000:01:00.0", "0x030000", "0x1002", "0x744c", "vfio-pci")
	h := Detect(pci, t.TempDir(), "", gid(0))
	if h.Usable() || h.Reason() != "reserved_for_vms" {
		t.Errorf("Usable = %v, Reason = %q", h.Usable(), h.Reason())
	}
}

func TestReservedFileNeedsAWholeLine(t *testing.T) {
	pci := t.TempDir()
	addCard(t, pci, "0000:01:00.0", "0x030000", "0x8086", "0x4680", "i915")
	for _, line := range []string{"# 0000:01:00.0", "foo 0000:01:00.0", "0000:01:00.0 foo"} {
		if h := Detect(pci, t.TempDir(), reservedFile(t, line+"\n"), gid(0)); len(h.Reserved) != 0 {
			t.Errorf("%q must reserve nothing", line)
		}
	}
	if h := Detect(pci, t.TempDir(), reservedFile(t, "0000:01:00.0\r\n"), gid(0)); len(h.Reserved) != 1 {
		t.Error("a CRLF line must still reserve")
	}
}

func TestOnlyNvidiaReservedByFileIsNotUsable(t *testing.T) {
	pci := t.TempDir()
	addCard(t, pci, "0000:01:00.0", "0x030200", "0x10de", "0x2204", "nvidia")
	h := Detect(pci, t.TempDir(), reservedFile(t, "0000:01:00.0\n"), gid(0))
	if !h.AllNvidiaReserved() {
		t.Fatal("AllNvidiaReserved = false")
	}
	if h.Usable() || h.Reason() != "reserved_for_vms" {
		t.Errorf("Usable = %v, Reason = %q", h.Usable(), h.Reason())
	}
}

func TestDetectSaysWhichRenderNodeBelongsToWhichCard(t *testing.T) {
	pci, dri := t.TempDir(), t.TempDir()
	addCard(t, pci, "0000:00:02.0", "0x030000", "0x8086", "0x4680", "i915")
	addCard(t, pci, "0000:01:00.0", "0x030000", "0x10de", "0x2684", "nvidia")
	addNode(t, dri, "renderD128")
	addNode(t, dri, "renderD129")
	for addr, node := range map[string]string{"0000:00:02.0": "renderD128", "0000:01:00.0": "renderD129"} {
		if err := os.MkdirAll(filepath.Join(pci, addr, "drm", node), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	h := Detect(pci, dri, reservedFile(t, "0000:01:00.0\n"), gid(104))

	if len(h.Cards) != 1 || h.Cards[0].RenderNode != filepath.Join(dri, "renderD128") {
		t.Errorf("free card = %+v", h.Cards)
	}
	if len(h.Reserved) != 1 || h.Reserved[0].RenderNode != filepath.Join(dri, "renderD129") {
		t.Errorf("reserved card = %+v", h.Reserved)
	}
	if got := h.Cards[0].ByPathRender(); got != "/dev/dri/by-path/pci-0000:00:02.0-render" {
		t.Errorf("ByPathRender = %q", got)
	}
}
