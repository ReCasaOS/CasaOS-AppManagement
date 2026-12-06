package service

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/constants"
)

// What a clone of another box leaves as this box's own. The rule: a file that
// describes this machine's disks, network interfaces or installed modules, or
// that makes this box this box, stays; anything else is copied.
//
//	/var/lib/casaos/fleet, tls           identity: this box's place in a fleet, its certificates
//	/var/lib/tailscale/tailscaled.state  identity: this box's place on a relay's private network
//	/var/lib/casaos-mcp/tokens.json      identity: the tokens of this box's accounts for their assistants
//	/var/lib/casaos/virt-definitions     machine: the VMs whose disks are on the other box
//	/var/lib/casaos/docker_root          machine: where Docker keeps its data on these disks
//	/var/lib/casaos/set-aside            machine: what LocalStorage moved out of a merge mount
//	                                     point on these disks (service/v2/set_aside.go)
//	<DBPath>/user-service.key            identity: signs this box's sessions
//	<DBPath>/local-storage.db, .json,    machine: the disks, merges and spin-down of these
//	  btrfs.json, snapraid.json/.conf,   disks (LocalStorage)
//	  spindown.json
//	/etc/casaos/modules                  machine: the modules installed on this box
//	/etc/casaos/smb-discovery.conf       machine: the network interfaces Samba is told to use
//	/etc/casaos/local-storage.conf       machine: whether the disks of this box are merged, auto-mounted
//	/var/lib/casaos/gateway/*            copied: nothing there names this machine (the bans in
//	                                     progress are already excluded from a backup)
//	/etc/casaos/casaos.conf, gateway.ini copied: settings
//
// The installer sets DBPath to /var/lib/casaos/db, the code default is the data
// root itself, so the same files are looked for in both places.

// cloneDBFiles are the files LocalStorage and UserService keep under DBPath.
var cloneDBFiles = []struct{ name, class, reason string }{
	{"user-service.key", "identity", "the key that signs this box's sessions: this box's own"},
	{"local-storage.db", "machine", "the disks and merges of this machine"},
	{"local-storage.db-wal", "machine", "the disks and merges of this machine"},
	{"local-storage.db-shm", "machine", "the disks and merges of this machine"},
	{"local-storage.json", "machine", "the disks and merges of this machine"},
	{"btrfs.json", "machine", "the btrfs mirror of this machine's disks"},
	{"snapraid.json", "machine", "the SnapRAID array of this machine's disks"},
	{"snapraid.conf", "machine", "the SnapRAID array of this machine's disks"},
	{"spindown.json", "machine", "the spin-down times of this machine's disks"},
}

// cloneTop are the folders of the data root a clone leaves out whole.
var cloneTop = []struct{ name, class, reason string }{
	{"fleet", "identity", "this box's place in a fleet"},
	{"tls", "identity", "this box's certificates"},
	{"docker_root", "machine", "where Docker keeps its data on this machine's disks"},
	{"set-aside", "machine", "what was moved out of a merge mount point on this machine's disks"},
}

// cloneLeft finds target among what a clone leaves out: the class and why.
func cloneLeft(target string) (class, reason string) {
	if path.Clean(target) == tailscaleStatePath {
		return "identity", "this box's place on a relay's private network"
	}
	if path.Clean(target) == vmDefinitionsPath {
		return "machine", "the other box's virtual machines: their disks are not on this machine"
	}
	if path.Clean(target) == mcpTokensPath {
		return "identity", "the MCP tokens of the other box's accounts"
	}
	rel, under := strings.CutPrefix(path.Clean(target), path.Clean(systemDataRoot)+"/")
	if !under {
		return "", ""
	}
	for _, t := range cloneTop {
		if rel == t.name || strings.HasPrefix(rel, t.name+"/") {
			return t.class, t.reason
		}
	}
	for _, f := range cloneDBFiles {
		if rel == f.name {
			return f.class, f.reason
		}
	}

	return "", ""
}

// cloneLeftOut is why a clone does not restore target, "" when it does.
func cloneLeftOut(target string) string {
	_, reason := cloneLeft(target)

	return reason
}

// cloneKeptPaths are the paths inside entries a clone does restore whole that
// stay this box's.
func cloneKeptPaths() []string {
	kept := []string{moduleFichesDir(), path.Join(cloneEtcDir, "smb-discovery.conf"), path.Join(cloneEtcDir, "local-storage.conf")}
	for _, f := range cloneDBFiles {
		kept = append(kept, path.Join(systemDataRoot, "db", f.name))
	}

	return append(kept, moduleSamples()...)
}

// cloneEtcDir is the configuration folder of the box, where the kept files of
// a clone live besides the data root.
var cloneEtcDir = "/etc/casaos"

// cloneKeptDir holds the copies of this box's own files while a clone restores
// the folders around them.
var cloneKeptDir = filepath.Join(constants.DefaultDataPath, "clone-kept")

type keptEntry struct {
	Path    string `json:"path"`
	Present bool   `json:"present"`
}

func keptList() string { return keptListIn(cloneKeptDir) }

func keptListIn(dir string) string { return filepath.Join(dir, "kept.json") }

// ErrKeptPending is what a task that needs this box's own files says while a clone still
// holds them aside.
var ErrKeptPending = errors.New("this box's own files, set aside by a clone, are not back yet: resume the clone")

// keptPending is whether a clone still holds this box's own files aside: until they are back,
// the database folder may hold the other box's.
func keptPending() bool {
	_, err := os.Stat(keptList())

	// a list that cannot be told from absent counts as there: refusing is the safe side
	return !errors.Is(err, os.ErrNotExist)
}

// keptSyncCommand flushes what was copied to or from dir. A clone's copies sit on several
// disks; the module fiches only on the system's, and a plain restore must not wait for
// every other disk of the box.
func keptSyncCommand(dir string) []string {
	if dir == cloneKeptDir {
		return []string{"sync"}
	}

	return []string{"sync", "-f", dir, cloneEtcDir}
}

func syncKept(dir string) error {
	command := keptSyncCommand(dir)
	if _, err := os.Stat(cloneEtcDir); errors.Is(err, os.ErrNotExist) && len(command) > 3 {
		// no configuration folder: nothing was copied to or from it
		command = command[:3]
	}
	if out, err := exec.Command(command[0], command[1:]...).CombinedOutput(); err != nil {
		return fmt.Errorf("flush to disk: %w: %s", err, strings.TrimSpace(string(out)))
	}

	return nil
}

// copyAll copies src (file or folder) to dst, modes and owners kept.
func copyAll(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if out, err := exec.Command("cp", "-a", "--", src, dst).CombinedOutput(); err != nil {
		return fmt.Errorf("copy %s: %w: %s", src, err, strings.TrimSpace(string(out)))
	}

	return nil
}

// keepAside copies paths under cloneKeptDir, then writes the list of them last.
// With a list already there it does nothing: the files now on disk may be the
// restored ones, and the copies must stay this box's. A cut before the list is
// written leaves copies the next call redoes from the live files.
func keepAside(paths []string) error { return keepAsideIn(cloneKeptDir, paths) }

// keepAsideIn is keepAside with the folder the copies and their list go to.
func keepAsideIn(dir string, paths []string) error {
	// the copies of root's keys and databases are not for other users
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if _, err := os.Stat(keptListIn(dir)); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	list := make([]keptEntry, 0, len(paths))
	for _, p := range paths {
		copied := filepath.Join(dir, p)
		if err := os.RemoveAll(copied); err != nil {
			return err
		}
		_, err := os.Lstat(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err == nil {
			if err := copyAll(p, copied); err != nil {
				return err
			}
		}
		list = append(list, keptEntry{Path: p, Present: err == nil})
	}
	content, err := json.Marshal(list)
	if err != nil {
		return err
	}
	// cp does not flush: the copies must be on disk before the list says they are
	if err := syncKept(dir); err != nil {
		return err
	}

	return writeSecret(keptListIn(dir), content)
}

// putKeptBack gives each kept path back its copy, or removes it if it was
// absent when kept. It can be run again after a cut: the list and the copies go
// only when everything is back.
func putKeptBack() error { return putKeptBackFrom(cloneKeptDir) }

// putKeptBackFrom is putKeptBack for the copies and the list kept in dir.
func putKeptBackFrom(dir string) error {
	content, err := os.ReadFile(keptListIn(dir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var list []keptEntry
	if err := json.Unmarshal(content, &list); err != nil {
		return fmt.Errorf("read the list of kept files: %w", err)
	}
	if slices.ContainsFunc(list, func(e keptEntry) bool { return e.Path == moduleFichesDir() }) {
		// the samples now there may be the backup's, also after a step that failed or was
		// cut: only those of the list are this machine's
		for _, sample := range moduleSamples() {
			if err := os.Remove(sample); err != nil {
				return err
			}
		}
	}
	for _, e := range list {
		if err := os.RemoveAll(e.Path); err != nil {
			return err
		}
		if e.Present {
			if err := copyAll(filepath.Join(dir, e.Path), e.Path); err != nil {
				return err
			}
		}
	}
	// the originals must be on disk before the list that guards them goes
	if err := syncKept(dir); err != nil {
		return err
	}
	// the list first: once it is gone nothing needs the copies, so a cut while
	// removing them leaves only leftovers that the next keepAside clears
	if err := os.Remove(keptListIn(dir)); err != nil {
		return err
	}

	return os.RemoveAll(dir)
}

// clearTelemetryID empties the id of the telemetry file, which a clone brings
// from the other box: this box makes its own at the next send. Every other field
// stays, those this version does not know too.
func clearTelemetryID(file string) error {
	content, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	fields := map[string]stdjson.RawMessage{}
	if err := stdjson.Unmarshal(content, &fields); err != nil {
		return fmt.Errorf("read %s: %w", file, err)
	}
	fields["id"] = stdjson.RawMessage(`""`)
	content, err = stdjson.Marshal(fields)
	if err != nil {
		return err
	}

	return writeSecret(file, content)
}

// cloneOffReason is why everything that came with a clone's settings stays off.
const cloneOffReason = "it came with the settings of the box this one was cloned from: two boxes writing to one destination mix their backups, and the retention of one deletes those of the other"

// ErrCloneSharedDestination is a backup schedule switched on toward a destination the
// box this one was cloned from also writes to.
var ErrCloneSharedDestination = errors.New("this destination is used by the box this one was cloned from")

// CloneMarker is what a closed clone remembers: the destinations its schedules came with.
type CloneMarker struct {
	Destinations []string  `json:"destinations"`
	At           time.Time `json:"at"`
}

var CloneMarkerPath = filepath.Join(constants.DefaultDataPath, "clone.json")

// LoadCloneMarker is nil, nil on a box that was never cloned.
func LoadCloneMarker() (*CloneMarker, error) {
	content, err := os.ReadFile(CloneMarkerPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	marker := &CloneMarker{}
	if err := stdjson.Unmarshal(content, marker); err != nil {
		return nil, fmt.Errorf("the clone marker cannot be read: %w", err)
	}

	return marker, nil
}

// writeCloneMarker writes the destinations of the schedules and the one the clone was read
// from, when it is known: the other box backs up to that one too.
func writeCloneMarker(schedules []BackupSchedule, source string) error {
	marker := CloneMarker{Destinations: []string{}, At: time.Now().UTC()}
	if source != "" {
		marker.Destinations = append(marker.Destinations, source)
	}
	for _, schedule := range schedules {
		if !slices.Contains(marker.Destinations, schedule.Destination) {
			marker.Destinations = append(marker.Destinations, schedule.Destination)
		}
	}
	content, err := stdjson.MarshalIndent(marker, "", "  ")
	if err != nil {
		return err
	}

	return writeSecret(CloneMarkerPath, content)
}

// cloneGuard refuses a schedule newly switched on toward a destination of the box this one
// was cloned from, unless the owner confirmed it.
func cloneGuard(before, after []BackupSchedule, marker *CloneMarker, confirmed bool) error {
	if marker == nil || confirmed {
		return nil
	}
	wasOn := func(next BackupSchedule) bool {
		return slices.ContainsFunc(before, func(old BackupSchedule) bool {
			return old.Enabled && old.App == next.App && old.Destination == next.Destination
		})
	}
	for _, next := range after {
		if next.Enabled && slices.Contains(marker.Destinations, next.Destination) && !wasOn(next) {
			return ErrCloneSharedDestination
		}
	}

	return nil
}

// GuardCloneSchedules is cloneGuard against the marker on disk.
func GuardCloneSchedules(before, after []BackupSchedule, confirmed bool) error {
	marker, err := LoadCloneMarker()
	if err != nil {
		return err
	}

	return cloneGuard(before, after, marker, confirmed)
}
