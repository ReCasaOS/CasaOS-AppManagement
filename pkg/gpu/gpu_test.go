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

	h := Detect(pci, dri, gid(104))

	if want := []Card{{"intel", "Intel GPU (8086:4680)", "i915"}}; !reflect.DeepEqual(h.Cards, want) {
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
	if h := Detect(pci, t.TempDir(), gid(0)); len(h.Cards) != 0 {
		t.Errorf("Cards = %+v, want none", h.Cards)
	}
}

func TestDetectSkipsAServerBoardDisplayChip(t *testing.T) {
	// the display chip of a server board's BMC (Matrox G200eW) has no engine an app can use, driver or not
	pci := t.TempDir()
	addCard(t, pci, "0000:03:03.0", "0x030000", "0x102b", "0x0532", "mgag200")
	h := Detect(pci, t.TempDir(), gid(0))
	if len(h.Cards) != 0 || h.Reason() != "no_card" {
		t.Errorf("Cards = %+v, Reason = %q; want none, no_card", h.Cards, h.Reason())
	}
}

func TestDetectServerBoardChipBesideNVIDIA(t *testing.T) {
	// the BMC chip (ASPEED here) must not hide that NVIDIA is the only card: nvidia-drm's render node serves no app alone
	pci, dri := t.TempDir(), t.TempDir()
	addCard(t, pci, "0000:03:00.0", "0x030000", "0x1a03", "0x2000", "ast")
	addCard(t, pci, "0000:41:00.0", "0x030000", "0x10de", "0x2204", "nvidia")
	addNode(t, dri, "renderD128")
	h := Detect(pci, dri, gid(104))
	h.NVIDIA = NvidiaNoToolkit
	if h.Usable() || h.Reason() != "nvidia_no_toolkit" {
		t.Errorf("Usable = %v, Reason = %q; want false, nvidia_no_toolkit", h.Usable(), h.Reason())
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
	h := Detect(pci, t.TempDir(), gid(0))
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
	h := Detect(pci, t.TempDir(), gid(0))
	if h.Cards[0].Driver != "" {
		t.Errorf("Driver = %q, want empty", h.Cards[0].Driver)
	}
	if got := h.Reason(); got != "no_render_node" {
		t.Errorf("Reason = %q", got)
	}
}

func TestDetectMissingDirs(t *testing.T) {
	h := Detect("/nonexistent/pci", "/nonexistent/dri", gid(0))
	if !reflect.DeepEqual(h, Host{}) || h.Reason() != "no_card" {
		t.Errorf("Host = %+v, Reason = %q", h, h.Reason())
	}
}

func TestGIDUnreadable(t *testing.T) {
	dri := t.TempDir()
	node := addNode(t, dri, "renderD128")
	h := Detect(t.TempDir(), dri, func(string) (int, error) { return 0, errors.New("boom") })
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
			SMI: func(context.Context) ([]NvidiaCard, error) { probed = true; return nil, tc.smiErr },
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

func TestParseSMICards(t *testing.T) {
	in := "0, GPU-aaaa, NVIDIA GeForce GTX 1080\n1, GPU-bbbb, Quadro P6000\n\n[N/A], GPU-cccc, X\n2, GPU-dddd, Name, with comma\n"
	want := []NvidiaCard{{0, "GPU-aaaa", "NVIDIA GeForce GTX 1080"}, {1, "GPU-bbbb", "Quadro P6000"}, {2, "GPU-dddd", "Name, with comma"}}
	if got := ParseSMICards([]byte(in)); !reflect.DeepEqual(got, want) {
		t.Errorf("ParseSMICards = %+v, want %+v", got, want)
	}
	for _, empty := range [][]byte{nil, []byte("")} {
		if got := ParseSMICards(empty); len(got) != 0 {
			t.Errorf("ParseSMICards(%q) = %+v, want none", empty, got)
		}
	}
}

var twoCards = []NvidiaCard{{Index: 0, UUID: "GPU-aaaa"}, {Index: 1, UUID: "GPU-bbbb"}}

var cdiCases = map[string]struct {
	devices   []string
	name      string // the CDI name of card 1, "" for none
	choosable bool
}{
	"uuid and index": {[]string{"nvidia.com/gpu=all", "nvidia.com/gpu=0", "nvidia.com/gpu=1", "nvidia.com/gpu=GPU-aaaa", "nvidia.com/gpu=GPU-bbbb"}, "nvidia.com/gpu=GPU-bbbb", true},
	"index only":     {[]string{"nvidia.com/gpu=all", "nvidia.com/gpu=0", "nvidia.com/gpu=1"}, "nvidia.com/gpu=1", true},
	"all only":       {[]string{"nvidia.com/gpu=all"}, "", false},
	"runtime only":   {nil, "", true},
	"one card named": {[]string{"nvidia.com/gpu=all", "nvidia.com/gpu=0"}, "", false},
}

func TestNvidiaCDIName(t *testing.T) {
	for name, tc := range cdiCases {
		h := Host{NVIDIACards: twoCards, NVIDIADevices: tc.devices}
		got, ok := h.NvidiaCDIName(twoCards[1])
		if got != tc.name || ok != (tc.name != "") {
			t.Errorf("%s: NvidiaCDIName = %q, %v, want %q", name, got, ok, tc.name)
		}
	}
}

func TestNvidiaChoosable(t *testing.T) {
	for name, tc := range cdiCases {
		h := Host{NVIDIACards: twoCards, NVIDIADevices: tc.devices}
		if got := h.NvidiaChoosable(); got != tc.choosable {
			t.Errorf("%s: NvidiaChoosable = %v, want %v", name, got, tc.choosable)
		}
	}
	if (Host{}).NvidiaChoosable() {
		t.Error("no card: nothing to choose")
	}
}

func TestListsNvidiaCDI(t *testing.T) {
	if !(Host{NVIDIADevices: []string{"docker.com/gpu=webgpu", "nvidia.com/gpu=0"}}).ListsNvidiaCDI() {
		t.Error("an NVIDIA CDI device is listed")
	}
	if (Host{NVIDIADevices: []string{"docker.com/gpu=webgpu"}}).ListsNvidiaCDI() {
		t.Error("only another vendor's device is listed")
	}
}

func TestNvidiaCardOf(t *testing.T) {
	h := Host{NVIDIACards: twoCards}
	if c, ok := h.NvidiaCardOf("GPU-bbbb"); !ok || c != twoCards[1] {
		t.Errorf("NvidiaCardOf = %+v, %v", c, ok)
	}
	if _, ok := h.NvidiaCardOf("GPU-zzzz"); ok {
		t.Error("unknown UUID found")
	}
}

func TestGivesNvidiaCard(t *testing.T) {
	all, zero := "nvidia.com/gpu=all", "nvidia.com/gpu=0"
	for name, tc := range map[string]struct {
		state   string
		devices []string
		uuid    string
		want    bool
	}{
		"uuid listed":            {NvidiaReady, []string{all, "nvidia.com/gpu=GPU-bbbb"}, "GPU-bbbb", true},
		"index only":             {NvidiaReady, []string{all, zero, "nvidia.com/gpu=1"}, "GPU-bbbb", true},
		"all only":               {NvidiaReady, []string{all}, "GPU-bbbb", false},
		"nothing listed":         {NvidiaReady, nil, "GPU-bbbb", true},
		"partial, listed card":   {NvidiaReady, []string{all, zero}, "GPU-aaaa", true},
		"partial, unlisted card": {NvidiaReady, []string{all, zero}, "GPU-bbbb", false},
		"not ready":              {NvidiaNoToolkit, nil, "GPU-bbbb", false},
		"unknown uuid":           {NvidiaReady, []string{all, zero}, "GPU-zzzz", false},
	} {
		h := Host{NVIDIA: tc.state, NVIDIACards: twoCards, NVIDIADevices: tc.devices}
		if got := h.GivesNvidiaCard(tc.uuid); got != tc.want {
			t.Errorf("%s: GivesNvidiaCard = %v, want %v", name, got, tc.want)
		}
	}
}
