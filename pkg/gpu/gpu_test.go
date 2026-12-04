package gpu

import (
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

func TestReasonNoCard(t *testing.T) {
	if got := (Host{}).Reason(); got != "no_card" {
		t.Errorf("Reason = %q", got)
	}
}

func TestReasonNvidiaOnly(t *testing.T) {
	pci := t.TempDir()
	addCard(t, pci, "0000:01:00.0", "0x030200", "0x10de", "0x2204", "nvidia")
	h := Detect(pci, t.TempDir(), gid(0))
	if got := h.Reason(); got != "nvidia_not_supported" {
		t.Errorf("Reason = %q", got)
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
		"only NVIDIA cards, nvidia-drm render node": {Host{Cards: []Card{nvidia}, RenderNodes: node}, false, "nvidia_not_supported"},
		"no PCI card at all (ARM board)":            {Host{RenderNodes: node}, true, ""},
		"Intel and NVIDIA":                          {Host{Cards: []Card{intel, nvidia}, RenderNodes: node}, true, ""},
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
