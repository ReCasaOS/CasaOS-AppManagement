// Package gpu reads the host's graphics cards and DRM render nodes.
package gpu

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	SysPCI = "/sys/bus/pci/devices"
	DevDRI = "/dev/dri"
	// ReservedFile is written by the VM module: one PCI address per line, the cards kept for virtual machines.
	ReservedFile = "/var/lib/casaos/gpu-reserved"
)

type Card struct {
	Vendor string // "intel", "amd", "nvidia", "other"
	Name   string // "Intel GPU (8086:4680)"
	Driver string // bound driver name, "" if none
	// Address is the PCI address, "0000:01:00.0"
	Address string
	// Reserved: kept for virtual machines (listed in the reserved file, or bound to vfio-pci)
	Reserved bool
	// RenderNode is the card's render node under devDRI ("/dev/dri/renderD128"), "" if it has none
	RenderNode string
}

// ByPathRender is the udev link to the card's render node, which follows the card, not the node's number.
func (c Card) ByPathRender() string { return DevDRI + "/by-path/pci-" + c.Address + "-render" }

type RenderNode struct {
	Path string
	GID  int // -1 if unreadable
}

type Host struct {
	Cards []Card
	// Reserved holds the cards kept for virtual machines; Cards holds only the others
	Reserved    []Card
	RenderNodes []RenderNode
	NVIDIA      string // one of the Nvidia* states, "" when not probed
	// NVIDIACDI: Docker lists the CDI device NvidiaCDIAll, read in the same probe run as NVIDIA
	NVIDIACDI bool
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
// A missing or unreadable folder gives an empty Host, never an error. A card whose address is a
// line of reservedFile, or that vfio-pci drives, goes to Host.Reserved; a missing or unreadable
// reservedFile reserves nothing.
func Detect(sysPCI, devDRI, reservedFile string, gidOf func(path string) (int, error)) Host {
	var h Host
	list, _ := os.ReadFile(reservedFile)
	byFile := strings.Split(string(list), "\n")
	kept := map[string]bool{} // render nodes of reserved cards: they stay while the card keeps its host driver
	devs, _ := os.ReadDir(sysPCI)
	for _, d := range devs {
		dir := filepath.Join(sysPCI, d.Name())
		if !strings.HasPrefix(readHex(dir, "class"), "0x03") {
			continue
		}
		vendor, label := "other", "GPU"
		if v, ok := vendors[readHex(dir, "vendor")]; ok {
			vendor, label = v[0], v[1]
		}
		// shortcut: no model name (pci.ids), add it if the label gets in the way
		c := Card{Vendor: vendor, Name: fmt.Sprintf("%s (%s:%s)", label,
			strings.TrimPrefix(readHex(dir, "vendor"), "0x"), strings.TrimPrefix(readHex(dir, "device"), "0x"))}
		if target, err := os.Readlink(filepath.Join(dir, "driver")); err == nil {
			c.Driver = filepath.Base(target)
		}
		c.Address = d.Name()
		drm, _ := os.ReadDir(filepath.Join(dir, "drm"))
		for _, n := range drm {
			if strings.HasPrefix(n.Name(), "renderD") {
				c.RenderNode = filepath.Join(devDRI, n.Name())
			}
		}
		if c.Reserved = c.Driver == "vfio-pci" || slices.ContainsFunc(byFile, func(l string) bool { return strings.EqualFold(strings.TrimSpace(l), c.Address) }); c.Reserved {
			h.Reserved = append(h.Reserved, c)
			for _, n := range drm {
				kept[n.Name()] = true
			}
		} else {
			h.Cards = append(h.Cards, c)
		}
	}
	nodes, _ := os.ReadDir(devDRI) // sorted by name
	for _, n := range nodes {
		if !strings.HasPrefix(n.Name(), "renderD") || kept[n.Name()] {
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

// Reason is "" when Usable, else "reserved_for_vms", "no_card", "nvidia_<state>" or "no_render_node".
func (h Host) Reason() string {
	switch {
	case h.Usable():
		return ""
	case len(h.Cards) == 0 && len(h.Reserved) > 0:
		return "reserved_for_vms"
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

// NvidiaCDIAll is the CDI device the NVIDIA Container Toolkit writes for every card: Docker serves
// it as soon as it lists it, where `gpus: all` waits for a Docker restart.
const NvidiaCDIAll = "nvidia.com/gpu=all"

// HasCDIAll reports whether Docker's discovered devices list NvidiaCDIAll.
func HasCDIAll(devices []string) bool { return slices.Contains(devices, NvidiaCDIAll) }

// Probes is what NvidiaState asks the host, injected for tests.
type Probes struct {
	LookPath func(file string) (string, error)
	SMI      func(ctx context.Context) error // nvidia-smi answers
	// Docker returns the daemon's runtime names and discovered device IDs (docker info:
	// Runtimes, DiscoveredDevices[].ID).
	Docker func(ctx context.Context) (runtimes, devices []string, err error)
}

// AllNvidiaReserved reports whether every NVIDIA card is kept for virtual machines: nvidia-smi
// still sees such a card, so the NVIDIA probe must not run for apps.
// shortcut: a free NVIDIA card beside a reserved one still asks for all cards; needs per-device ids.
func (h Host) AllNvidiaReserved() bool {
	return !h.HasNVIDIACard() && slices.ContainsFunc(h.Reserved, func(c Card) bool { return c.Vendor == "nvidia" })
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
	if smiErr != nil || p.SMI(ctx) != nil {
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
