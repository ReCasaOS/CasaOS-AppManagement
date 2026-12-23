// Package gpu reads the host's graphics cards and DRM render nodes.
package gpu

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	SysPCI = "/sys/bus/pci/devices"
	DevDRI = "/dev/dri"
)

type Card struct {
	Vendor string // "intel", "amd", "nvidia"
	Name   string // "Intel GPU (8086:4680)"
	Driver string // bound driver name, "" if none
}

type RenderNode struct {
	Path string
	GID  int // -1 if unreadable
}

type Host struct {
	Cards       []Card
	RenderNodes []RenderNode
	NVIDIA      string // one of the Nvidia* states, "" when not probed
	// NVIDIACDI: Docker lists the CDI device NvidiaCDIAll, read in the same probe run as NVIDIA
	NVIDIACDI bool
	// NVIDIACards and NVIDIADevices (Docker's discovered device IDs) come from that run too
	NVIDIACards   []NvidiaCard
	NVIDIADevices []string
}

// NvidiaCard is one card as nvidia-smi lists it.
type NvidiaCard struct {
	Index      int
	UUID, Name string
}

// ParseSMICards reads `nvidia-smi --query-gpu=index,uuid,name --format=csv,noheader`.
func ParseSMICards(out []byte) []NvidiaCard {
	var cards []NvidiaCard
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.SplitN(line, ",", 3) // the name may hold commas
		if len(f) != 3 {
			continue
		}
		index, err := strconv.Atoi(strings.TrimSpace(f[0]))
		uuid := strings.TrimSpace(f[1])
		if err != nil || uuid == "" {
			continue
		}
		cards = append(cards, NvidiaCard{Index: index, UUID: uuid, Name: strings.TrimSpace(f[2])})
	}
	return cards
}

var vendors = map[string][2]string{
	"0x8086": {"intel", "Intel GPU"},
	"0x1002": {"amd", "AMD GPU"},
	"0x10de": {"nvidia", "NVIDIA GPU"},
}

func readHex(dir, file string) string {
	b, _ := os.ReadFile(filepath.Join(dir, file))
	return strings.ToLower(strings.TrimSpace(string(b)))
}

// Detect reads sysPCI and devDRI; gidOf returns a file's group (injected for tests).
// A missing or unreadable folder gives an empty Host, never an error.
func Detect(sysPCI, devDRI string, gidOf func(path string) (int, error)) Host {
	var h Host
	devs, _ := os.ReadDir(sysPCI)
	for _, d := range devs {
		dir := filepath.Join(sysPCI, d.Name())
		if !strings.HasPrefix(readHex(dir, "class"), "0x03") {
			continue
		}
		// another vendor's display device is a server board's BMC chip (Matrox, ASPEED) or a VM's
		// emulated screen: no engine an app can use. A real one with a render node still serves,
		// as on a board with no PCI card.
		v, ok := vendors[readHex(dir, "vendor")]
		if !ok {
			continue
		}
		// shortcut: no model name (pci.ids), add it if the label gets in the way
		c := Card{Vendor: v[0], Name: fmt.Sprintf("%s (%s:%s)", v[1],
			strings.TrimPrefix(readHex(dir, "vendor"), "0x"), strings.TrimPrefix(readHex(dir, "device"), "0x"))}
		if target, err := os.Readlink(filepath.Join(dir, "driver")); err == nil {
			c.Driver = filepath.Base(target)
		}
		h.Cards = append(h.Cards, c)
	}
	nodes, _ := os.ReadDir(devDRI) // sorted by name
	for _, n := range nodes {
		if !strings.HasPrefix(n.Name(), "renderD") {
			continue
		}
		p := filepath.Join(devDRI, n.Name())
		g, err := gidOf(p)
		if err != nil {
			g = -1
		}
		h.RenderNodes = append(h.RenderNodes, RenderNode{Path: p, GID: g})
	}
	return h
}

// DRIUsable reports whether at least one render node exists and the cards, if any, are not all
// NVIDIA (those go through the NVIDIA runtime, not /dev/dri). A host with no PCI card (an ARM
// board) is usable from its render node alone.
func (h Host) DRIUsable() bool { return len(h.RenderNodes) > 0 && !h.nvidiaOnly() }

// Usable reports whether the switch can serve something: DRI nodes or a ready NVIDIA stack.
func (h Host) Usable() bool { return h.DRIUsable() || h.NVIDIA == NvidiaReady }

func (h Host) nvidiaOnly() bool {
	for _, c := range h.Cards {
		if c.Vendor != "nvidia" {
			return false
		}
	}
	return len(h.Cards) > 0
}

// Reason is "" when Usable, else "no_card", "nvidia_<state>" or "no_render_node".
func (h Host) Reason() string {
	switch {
	case h.Usable():
		return ""
	case len(h.Cards) == 0 && h.NVIDIA == "":
		return "no_card"
	case (h.nvidiaOnly() || len(h.Cards) == 0) && h.NVIDIA != "":
		return "nvidia_" + h.NVIDIA
	case h.nvidiaOnly():
		return "nvidia_not_supported" // not probed: what the API has always answered here
	}
	return "no_render_node"
}

// NVIDIA states, in the order they are decided.
const (
	NvidiaNone          = ""               // no NVIDIA card seen, no nvidia-smi on the PATH
	NvidiaNoDriver      = "no_driver"      // nvidia-smi missing, failing or too slow
	NvidiaNoToolkit     = "no_toolkit"     // nvidia-ctk missing from the PATH
	NvidiaNotConfigured = "not_configured" // Docker has neither an "nvidia" runtime nor a discovered "nvidia.com/gpu" device
	NvidiaReady         = "ready"
)

const nvidiaCDIPrefix = "nvidia.com/gpu="

// NvidiaCDIAll is the CDI device the NVIDIA Container Toolkit writes for every card: Docker serves
// it as soon as it lists it, where `gpus: all` waits for a Docker restart.
const NvidiaCDIAll = "nvidia.com/gpu=all"

// HasCDIAll reports whether Docker's discovered devices list NvidiaCDIAll.
func HasCDIAll(devices []string) bool { return slices.Contains(devices, NvidiaCDIAll) }

// NvidiaCardOf returns the card with that UUID.
func (h Host) NvidiaCardOf(uuid string) (NvidiaCard, bool) {
	for _, c := range h.NVIDIACards {
		if c.UUID == uuid {
			return c, true
		}
	}
	return NvidiaCard{}, false
}

// NvidiaCDIName is the CDI device Docker lists for c alone, by UUID first: an index can move.
func (h Host) NvidiaCDIName(c NvidiaCard) (string, bool) {
	for _, name := range []string{nvidiaCDIPrefix + c.UUID, nvidiaCDIPrefix + strconv.Itoa(c.Index)} {
		if slices.Contains(h.NVIDIADevices, name) {
			return name, true
		}
	}
	return "", false
}

// ListsNvidiaCDI reports whether Docker lists any NVIDIA CDI device.
func (h Host) ListsNvidiaCDI() bool {
	return slices.ContainsFunc(h.NVIDIADevices, func(d string) bool { return strings.HasPrefix(d, nvidiaCDIPrefix) })
}

// GivesNvidiaCard reports whether a start would give a service that card alone.
func (h Host) GivesNvidiaCard(uuid string) bool {
	card, found := h.NvidiaCardOf(uuid)
	if h.NVIDIA != NvidiaReady || !found {
		return false
	}
	_, listed := h.NvidiaCDIName(card)
	return listed || !h.ListsNvidiaCDI()
}

// NvidiaChoosable reports whether one card can be asked for: by the runtime when Docker lists no
// NVIDIA CDI device, else only when every card has a CDI name of its own.
func (h Host) NvidiaChoosable() bool {
	if len(h.NVIDIACards) == 0 {
		return false
	}
	return !h.ListsNvidiaCDI() || !slices.ContainsFunc(h.NVIDIACards, func(c NvidiaCard) bool {
		_, ok := h.NvidiaCDIName(c)
		return !ok
	})
}

// Probes is what NvidiaState asks the host, injected for tests.
type Probes struct {
	LookPath func(file string) (string, error)
	SMI      func(ctx context.Context) ([]NvidiaCard, error) // nvidia-smi answers, with its cards
	// Docker returns the daemon's runtime names and discovered device IDs (docker info:
	// Runtimes, DiscoveredDevices[].ID).
	Docker func(ctx context.Context) (runtimes, devices []string, err error)
}

// HasNVIDIACard reports whether the PCI scan saw an NVIDIA card; nvidia-smi can still be there
// without one (a passthrough the scan misses).
func (h Host) HasNVIDIACard() bool {
	for _, c := range h.Cards {
		if c.Vendor == "nvidia" {
			return true
		}
	}
	return false
}

// NvidiaState stops at the first failing step; with no NVIDIA card and no nvidia-smi it runs no
// probe beyond the PATH lookup.
func NvidiaState(ctx context.Context, h Host, p Probes) string {
	_, smiErr := p.LookPath("nvidia-smi")
	if smiErr != nil && !h.HasNVIDIACard() {
		return NvidiaNone
	}
	if smiErr != nil {
		return NvidiaNoDriver
	}
	if _, err := p.SMI(ctx); err != nil {
		return NvidiaNoDriver
	}
	if _, err := p.LookPath("nvidia-ctk"); err != nil {
		return NvidiaNoToolkit
	}
	runtimes, devices, err := p.Docker(ctx)
	if err != nil {
		return NvidiaNotConfigured
	}
	for _, r := range runtimes {
		if r == "nvidia" {
			return NvidiaReady
		}
	}
	for _, d := range devices {
		if strings.HasPrefix(d, "nvidia.com/gpu") {
			return NvidiaReady
		}
	}
	return NvidiaNotConfigured
}
