// Package gpu reads the host's graphics cards and DRM render nodes.
package gpu

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	SysPCI = "/sys/bus/pci/devices"
	DevDRI = "/dev/dri"
)

type Card struct {
	Vendor string // "intel", "amd", "nvidia", "other"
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

// Usable reports whether at least one render node exists and the cards, if any, are not all
// NVIDIA (not supported yet; nvidia-drm makes a render node). A host with no PCI card (an ARM
// board) is usable from its render node alone.
func (h Host) Usable() bool { return len(h.RenderNodes) > 0 && !h.nvidiaOnly() }

func (h Host) nvidiaOnly() bool {
	for _, c := range h.Cards {
		if c.Vendor != "nvidia" {
			return false
		}
	}
	return len(h.Cards) > 0
}

// Reason is "" when Usable, else "no_card", "nvidia_not_supported" or "no_render_node".
func (h Host) Reason() string {
	switch {
	case h.Usable():
		return ""
	case len(h.Cards) == 0:
		return "no_card"
	case h.nvidiaOnly():
		return "nvidia_not_supported"
	}
	return "no_render_node"
}
