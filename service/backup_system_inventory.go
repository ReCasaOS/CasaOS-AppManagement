package service

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/utils/constants"
)

// The box's own backup takes everything under the data folder except a named
// list, so a file a later version adds is backed up before anyone thinks of it.
// The fixed list (systemBackupPaths) stays: always copied, never capped.

// systemDataRoot is the data folder the inventory walks; ApplyDataPath moves it.
var systemDataRoot = constants.DefaultDataPath

// systemEntryCap is the size above which a new entry is left out and said so:
// a folder somebody dropped in the data folder must not turn the backup into a
// copy of their files.
const systemEntryCap int64 = 50 << 20

// systemSplit are the data folders whose children are listed one by one,
// because they hold both state and what must stay out.
var systemSplit = []string{"backups", "gateway", "git_apps", "domains"}

// systemExclusions are left out of the box backup, relative to the data folder
// (path.Match), each with the reason.
var systemExclusions = []struct{ pattern, reason string }{
	{"apps", "the apps are backed up on their own"},
	{"apps-removed", "the folders of apps that are gone, set aside by a cleanup: theirs, not the box's"},
	{"files", "the storage merged into /DATA: apps' and people's data, not the box's"},
	{"appstore", "downloaded again from the store"},
	{"www", "the web files are put back by the installer"},
	{"modules", "the modules are installed again by a rebuild"},
	{"modules-kept", "this machine's module fiches, held while a restore runs"},
	{"fleet-kept", "this box's place in its fleet, held while a restore runs"},
	{"virt-definitions-restored", "handed to the VM module by a rebuild under way"},
	{"geo", "a database downloaded again"},
	{"cache", "a cache, rebuilt on use"},
	{"stats", "statistics, rebuilt as they are taken"},
	{"os-upgrade", "state of an upgrade under way, meaningless on another box"},
	{"update", "the installers checked for an update, fetched and checked again at the next one"},
	// put back, a move a backup caught half-way would be finished or undone again
	{"docker-location.json", "where this machine keeps Docker's data and how its last move went: its disks, not its settings"},
	{"podman-apps.json", "which apps run on Podman here: a rebuild installs its apps on Docker"},
	{"podman-stopped.json", "the containers of this machine's Podman that were stopped"},
	{"podman-boot-id", "the last start of this machine"},
	{"*.notified", "a notice already shown, not state"},
	{"upgraded-from", "a marker of this machine's last upgrade"},
	{"fork-release", "a marker of this machine's release"},
	{"manifest", "the installer's list of files on this machine"},
	{"image_updates.json", "an update check, redone at the next one"},
	{"backups/restic", "the repository keys of this machine's own backups"},
	{"backups/runs.json", "the log of runs, which describes this machine's past"},
	{"backups/verifications.json", "the log of verifications, which describes this machine's past"},
	{"backups/verification-work", "where a verification reads a backup back to: its working folder, emptied when it ends"},
	{"backups/restic-checks.json", "the log of repository checks, which describes this machine's past"},
	{"backups/holding.json", "what is being held right now"},
	{"backups/bisync", "the state of a sync, rebuilt by the next one"},
	{"restored", "chosen files put aside by a restore, for the owner to read: not state"},
	{"rebuild.json", "a rebuild under way on this box, not state to carry to another"},
	{"clone-kept", "what a clone under way keeps of this box, not state to carry to another"},
	{"clone.json", "says this box was cloned from another: true of this box only"},
	{"rebuild-destination.conf", "the destination a rebuild under way keeps, keys included"},
	{"git_apps/work", "build worktrees, made again at the next deployment"},
	{"gateway/guard-state.json", "bans in progress, rewritten by the gateway from memory"},
	// the core names this file in pkg/share (DNSFile), and the two must agree
	{"domains/dns.json", "the Cloudflare token of the domains: saved again by the owner after a restore"},
	// the core saves each file of domains through a temporary one beside it: a power cut can leave it, token and all
	{"domains/.casaos-*", "a save the core did not finish, which may hold the Cloudflare token"},
}

// systemExcludedReason is why rel (relative to the data folder) is not backed
// up, "" when it is.
func systemExcludedReason(rel string) string {
	for _, e := range systemExclusions {
		if ok, _ := path.Match(e.pattern, rel); ok {
			return e.reason
		}
	}

	return ""
}

// dropExcludedUnder removes what the exclusions name under dir, a folder a restore put back whole: a backup
// made before the folder was split, by an older version on a box that already had such a file, could hold it.
func dropExcludedUnder(dir string) error {
	rel, under := strings.CutPrefix(path.Clean(dir), path.Clean(systemDataRoot)+"/")
	if !under {
		return nil
	}
	for _, e := range systemExclusions {
		if !strings.HasPrefix(e.pattern, rel+"/") {
			continue
		}
		// matched under the root as it is: a root with [ or * in its name is not a pattern
		found, err := iofs.Glob(os.DirFS(systemDataRoot), e.pattern)
		if err != nil {
			return err
		}
		for _, f := range found {
			if err := os.RemoveAll(filepath.Join(systemDataRoot, filepath.FromSlash(f))); err != nil {
				return err
			}
		}
	}

	return nil
}

// systemClass says what a path is for, by its top-level folder under the data
// folder: "identity" is what makes this box this box, "machine" what belongs to
// this machine's disks, "config" the rest.
func systemClass(p string) string {
	rel, under := strings.CutPrefix(path.Clean(p), path.Clean(systemDataRoot)+"/")
	if !under {
		// the one file outside the data folder that makes this box this box
		if class, _ := cloneLeft(p); class != "" {
			return class
		}

		return "config"
	}
	if class, _ := cloneLeft(path.Join(systemDataRoot, strings.SplitN(rel, "/", 2)[0])); class != "" {
		return class
	}

	return "config"
}

type systemChild struct {
	Name string
	Link bool
	// Special is a socket, a pipe or a device: copying one fails the whole backup
	Special bool
}

// systemFS is what the inventory reads of the box, a seam for tests.
type systemFS struct {
	List   func(dir string) ([]systemChild, error)
	Size   func(p string) int64
	Exists func(p string) bool
}

func realSystemFS() systemFS {
	return systemFS{
		List: func(dir string) ([]systemChild, error) {
			items, err := os.ReadDir(dir)
			if err != nil {
				return nil, err
			}
			children := make([]systemChild, 0, len(items))
			for _, item := range items {
				kind := item.Type()
				children = append(children, systemChild{
					Name:    item.Name(),
					Link:    kind&os.ModeSymlink != 0,
					Special: !kind.IsRegular() && !kind.IsDir() && kind&os.ModeSymlink == 0,
				})
			}

			return children, nil
		},
		Size: func(p string) int64 {
			// shortcut: what cannot be read counts for 0 bytes, so it is backed up
			// rather than left out; strict only if the cap must hold on bad files
			var total int64
			walkSize(p, &total)

			return total
		},
		Exists: pathExists,
	}
}

func walkSize(p string, total *int64) {
	info, err := os.Lstat(p)
	if err != nil {
		return
	}
	if !info.IsDir() {
		*total += info.Size()

		return
	}
	items, _ := os.ReadDir(p)
	for _, item := range items {
		if *total > systemEntryCap { // over the cap is all the cap needs to know
			return
		}
		walkSize(p+"/"+item.Name(), total)
	}
}

// fleetDir holds the files the core writes about this box's fleet.
var fleetDir = filepath.Join(constants.DefaultDataPath, "fleet")

// onRelayNetwork is whether this box is on a relay's private network: its fleet file, or
// the one of a member, names a relay. A file that cannot be read says no.
func onRelayNetwork() bool {
	for _, name := range []string{"relay.json", "member.json"} {
		raw, err := os.ReadFile(filepath.Join(fleetDir, name))
		if err != nil {
			continue
		}
		var f struct {
			Relay string `json:"relay"`
		}
		if stdjson.Unmarshal(raw, &f) == nil && f.Relay != "" {
			return true
		}
	}

	return false
}

// systemLegacyEntries is the fixed list, as entries, absent ones skipped.
func systemLegacyEntries(exists func(string) bool) []BackupEntry {
	paths := systemBackupPaths()
	entries := make([]BackupEntry, 0, len(paths))
	for _, p := range paths {
		entry := BackupEntry{Kind: BackupKindBind, Path: p, Target: p, Class: systemClass(p)}
		if !exists(p) {
			entry.Skip = "not present on this box"
		}
		entries = append(entries, entry)
	}

	return entries
}

// SystemBackupInventory lists what the box is, as backup entries: the fixed
// list first, then every other child of the data folder not on the exclusion
// list. An excluded one has no entry at all, so the skipped count is only what
// is missing from the backup.
func SystemBackupInventory(fs systemFS) ([]BackupEntry, error) {
	entries := systemLegacyEntries(fs.Exists)
	for i := range entries {
		if entries[i].Path == tailscaleStatePath && entries[i].Skip == "" && !onRelayNetwork() {
			entries[i].Skip = "this Tailscale is not a fleet's"
		}
	}
	have := map[string]bool{}
	for _, e := range entries {
		have[path.Clean(e.Path)] = true
	}

	children, err := fs.List(systemDataRoot)
	if err != nil {
		return nil, fmt.Errorf("the data folder %s could not be listed: %w", systemDataRoot, err)
	}

	type candidate struct {
		rel     string
		link    bool
		special bool
	}
	var found []candidate
	for _, c := range children {
		if !slices.Contains(systemSplit, c.Name) {
			found = append(found, candidate{c.Name, c.Link, c.Special})

			continue
		}
		// a split folder absent from this box is just absent
		grand, err := fs.List(path.Join(systemDataRoot, c.Name))
		if errors.Is(err, iofs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("%s could not be listed: %w", path.Join(systemDataRoot, c.Name), err)
		}
		for _, g := range grand {
			found = append(found, candidate{c.Name + "/" + g.Name, g.Link, g.Special})
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].rel < found[j].rel })

	for _, c := range found {
		p := path.Join(systemDataRoot, c.rel)
		if systemExcludedReason(c.rel) != "" || have[p] {
			continue
		}
		entry := BackupEntry{Kind: BackupKindBind, Path: p, Target: p, Class: systemClass(p)}
		switch {
		case c.link:
			entry.Skip = "a symbolic link is not followed"
		case c.special:
			entry.Skip = "not a file or a folder"
		case fs.Size(p) > systemEntryCap:
			entry.Skip = fmt.Sprintf("left out because of its size: over %d MB, and not part of the box's fixed list", systemEntryCap>>20)
		}
		entries = append(entries, entry)
	}

	return entries, nil
}

// systemRestorable is whether a restore may write target. The manifest comes from
// a destination, so from outside and possibly edited: only what is part of the
// box is written. That is the fixed list, wherever the data folder is, and what
// is strictly under the data folder in a shape the inventory makes (a child, or a
// child of a split folder) unless it, or a parent of it, is excluded. Not the
// data folder itself, nor a split folder whole: putting back backups/ would
// overwrite backups/restic, the repository keys.
func systemRestorable(target string) bool {
	if !path.IsAbs(target) || path.Clean(target) != target {
		return false
	}
	if slices.Contains(systemBackupPaths(), target) {
		return true
	}

	rel, under := strings.CutPrefix(target, path.Clean(systemDataRoot)+"/")
	if !under {
		return false
	}
	parts := strings.Split(rel, "/")
	// a backup made before domains was split holds it whole: the restore takes the token out of it
	// (dropExcludedUnder), and the mirror takes this box's away, as a restore of a newer backup leaves it out
	if len(parts) > 2 || (len(parts) == 2 && !slices.Contains(systemSplit, parts[0])) || (slices.Contains(systemSplit, rel) && rel != "domains") {
		return false
	}
	for p := rel; p != "."; p = path.Dir(p) {
		if systemExcludedReason(p) != "" {
			return false
		}
	}

	return true
}
