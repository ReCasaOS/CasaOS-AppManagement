// Package hostdev lists the host's devices an app can be given one by one, from a closed list.
package hostdev

import (
	"os"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
)

type Device struct {
	Path   string // on the host: /dev/...
	Kind   string
	Driver string // "" when sysfs binds none
	GID    int    // -1 when unreadable
	Group  string // "" when the host has no name for GID
	Name   string // the V4L2 name, "" elsewhere
}

// pattern is a glob under the dev root and the sysfs class its nodes are found in ("*": any).
type pattern struct{ glob, kind, class string }

// nodes is the closed list a node itself must match. Disks, memory and /dev as a whole are
// never in it.
var nodes = []pattern{
	{"dri/renderD*", "render", "drm"},
	{"dri/card*", "card", "drm"},
	{"video*", "video", "video4linux"},
	{"media*", "media", "media"},
	{"dma_heap/*", "dma_heap", "dma_heap"},
	{"rga", "hwaccel", "*"},
	{"mpp_service", "hwaccel", "*"},
	{"vpu*", "hwaccel", "*"},
	{"hailo*", "hwaccel", "*"},
	{"apex_*", "hwaccel", "*"},
	{"ttyUSB*", "serial", "tty"},
	{"ttyACM*", "serial", "tty"},
}

// byID links are listed under their own stable name, only when their target is in nodes.
var byID = pattern{"serial/by-id/*", "serial", "tty"}

type Host struct {
	Dev, Sys string
	IsChar   func(path string) bool // follows links
	GID      func(path string) (int, error)
	Group    func(gid int) string
}

// Default reads the real host.
var Default = Host{Dev: "/dev", Sys: "/sys", IsChar: isChar, GID: gpu.FileGID, Group: groupName}

func isChar(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func groupName(gid int) string {
	g, err := user.LookupGroupId(strconv.Itoa(gid))
	if err != nil {
		return ""
	}
	return g.Name
}

// match returns the node pattern rel (slash-separated, under the dev root) matches.
func match(rel string) (pattern, bool) {
	for _, p := range nodes {
		if ok, _ := path.Match(p.glob, rel); ok {
			return p, true
		}
	}
	return pattern{}, false
}

// List returns the devices sorted by pattern, then by name. A missing folder gives none, never
// an error.
func (h Host) List() []Device {
	dev, err := filepath.EvalSymlinks(h.Dev)
	if err != nil {
		return nil
	}
	var out []Device
	seen := map[string]bool{}
	for _, p := range append(nodes[:len(nodes):len(nodes)], byID) {
		found, _ := filepath.Glob(filepath.Join(dev, filepath.FromSlash(p.glob)))
		for _, f := range found {
			rel := filepath.ToSlash(strings.TrimPrefix(f, dev+string(filepath.Separator)))
			if seen[rel] {
				continue
			}
			seen[rel] = true
			// the target must itself be on the list: a by-id link to a disk, or a node that is a
			// link out of the dev root, is refused
			real, err := filepath.EvalSymlinks(f)
			if err != nil {
				continue
			}
			target, err := filepath.Rel(dev, real)
			if err != nil || strings.HasPrefix(target, "..") {
				continue
			}
			node, ok := match(filepath.ToSlash(target))
			if !ok || !h.IsChar(f) {
				continue
			}
			d := Device{Path: "/dev/" + rel, Kind: node.kind, GID: -1}
			if g, err := h.GID(f); err == nil {
				d.GID, d.Group = g, h.Group(g)
			}
			d.Driver, d.Name = h.sysfs(node.class, filepath.Base(real))
			out = append(out, d)
		}
	}
	return out
}

// sysfs reads the node's bound driver and, for a V4L2 node, its name.
func (h Host) sysfs(class, base string) (driver, name string) {
	dirs, _ := filepath.Glob(filepath.Join(h.Sys, "class", class, base))
	for _, dir := range dirs {
		if target, err := os.Readlink(filepath.Join(dir, "device", "driver")); err == nil {
			driver = filepath.Base(target)
		}
		if class == "video4linux" {
			b, _ := os.ReadFile(filepath.Join(dir, "name"))
			name = strings.TrimSpace(string(b))
		}
		if driver != "" {
			break
		}
	}
	return driver, name
}
