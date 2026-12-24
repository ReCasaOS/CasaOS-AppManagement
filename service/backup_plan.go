package service

import (
	"fmt"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Turning an inventory into a concrete set of copies, and a manifest saying what
// they were.
//
// The layout is chosen for the restore rather than for the copy. A backup is
// written once and read on the worst day of somebody's month, by a person who does
// not remember how it was made, possibly with nothing but a file browser -- so
// every file lands somewhere a person could put back by hand, and the manifest
// says where each one came from.

// BackupOperation is one copy: one host path to one place under the backup root.
type BackupOperation struct {
	Kind BackupKind `json:"kind"`
	// Source on this host
	Source string `json:"source"`
	// Destination relative to the root of this backup, always with forward slashes
	Destination string `json:"destination"`
	// Directory is true for a folder, false for a single file. rclone copies the
	// two with different calls, and getting it wrong copies a file's parent.
	Directory bool `json:"directory"`
	// Volume is the compose name of the volume this came from, when it came from one
	Volume string `json:"volume,omitempty"`
	// Service that mounted it, and where
	Service string `json:"service,omitempty"`
	Target  string `json:"target,omitempty"`
	// Class, for the box's own entries, as on BackupEntry
	Class string `json:"class,omitempty"`
	// Empty is true for a folder that held no file when it was copied. A copy keeps
	// files, and a folder only to put one in it, so nothing of such a folder is at
	// a stamped copy: a restore that asked for it would be told it is not there.
	// A repository keeps it, with its sub-folders and links (restoreMarkedFolder).
	// Optional, so the format version stays: an older reader ignores it.
	Empty bool `json:"empty,omitempty"`
	// Exclude is what was left out inside this folder, relative to Source, with
	// forward slashes: neither copied, nor deleted or written over by a restore.
	// Optional, so the format version stays.
	Exclude []string `json:"exclude,omitempty"`
}

// BackupManifest is written at the root of every backup, and is the only thing a
// restore needs to read.
type BackupManifest struct {
	// FormatVersion so a later reader knows what it is looking at. A backup outlives
	// the code that wrote it, which is the whole point of one.
	FormatVersion int    `json:"format_version"`
	App           string `json:"app"`
	// Operations, in the order they were planned
	Operations []BackupOperation `json:"operations"`
	// Bytes is the size of what the operations copied, measured on this host as
	// each one went: a file's size, the files under a folder added up. What the
	// destination holds may be less (restic keeps one copy of a block it has seen).
	Bytes int64 `json:"bytes,omitempty"`
	// Skipped says what was deliberately left out, with the reason, so the person
	// restoring finds out here rather than by noticing something missing later.
	Skipped []BackupEntry `json:"skipped,omitempty"`
	// ContainersStopped records whether the app was held still while this was
	// copied. A backup taken from a running database may not restore, and the only
	// thing worse than knowing that is not knowing it.
	ContainersStopped bool `json:"containers_stopped"`
	// AlsoStopped is the linked apps stopped for this copy, and NotStopped those that were to
	// be and were not: busy, or answering DNS (see holdLinked). Optional, so the format version
	// stays.
	AlsoStopped []string `json:"also_stopped,omitempty"`
	NotStopped  []string `json:"not_stopped,omitempty"`
	// Git is where the code of an app deployed from its repository comes from. Optional, so
	// the format version stays: an older reader ignores it.
	Git *BackupGit `json:"git,omitempty"`
	// MarksEmpty says the folders that held no file are marked (BackupOperation.Empty).
	// Optional, so the format version stays.
	MarksEmpty bool `json:"marks_empty,omitempty"`
}

// unmarked is a backup that may hold folders with no file it does not say are so:
// taken before they were marked. One that has a mark, or says it marks them, is not.
// What a destination holds nothing of in an unmarked backup is said missing rather
// than failing its readers: a part it lost looks the same there.
func (m BackupManifest) unmarked() bool {
	return !m.MarksEmpty && !slices.ContainsFunc(m.Operations, func(o BackupOperation) bool { return o.Empty })
}

// hollow says why a backup holds none of the app's data when every folder and volume
// it has was left out, by this box's settings, because Docker could not place it or
// because it is anonymous, or held files only in the folders left out inside it: only
// the compose file was copied, and the run must not read as a plain success. "" when it
// holds some data, or the app has none to hold (an empty folder is data, kept as such).
func (m BackupManifest) hollow() string {
	reasons := []string{}
	for _, o := range m.Operations {
		if o.Kind != BackupKindBind && o.Kind != BackupKindVolume {
			continue
		}
		if !o.Empty || len(o.Exclude) == 0 {
			return ""
		}
		reasons = []string{backupExclusionSkip}
	}

	for _, entry := range m.Skipped {
		data := entry.Kind == BackupKindBind || entry.Kind == BackupKindVolume
		leftOut := entry.Skip == backupExclusionSkip || entry.Skip == volumeNotPlaced || entry.Skip == volumeAnonymous
		if data && leftOut && !slices.Contains(reasons, entry.Skip) {
			reasons = append(reasons, entry.Skip)
		}
	}
	if len(reasons) == 0 {
		return ""
	}

	return "none of the app's data was copied, only its definition: every folder of it is " + strings.Join(reasons, ", or ")
}

// BackupGit is a git app's origin as a backup records it. Never a key or a token.
type BackupGit struct {
	Remote string `json:"remote"`
	Branch string `json:"branch"`
	Commit string `json:"commit"`
	// An app that follows tags: the mode, the tag the commit was deployed as, and the tag
	// filter. Omitted for a branch app, whose origin stays what older versions wrote.
	Follow      string `json:"follow,omitempty"`
	Tag         string `json:"tag,omitempty"`
	TagPattern  string `json:"tag_pattern,omitempty"`
	Prereleases bool   `json:"prereleases,omitempty"`
}

// volumeNotPlaced is why a volume Docker could not place is not copied.
const volumeNotPlaced = "Docker could not say where this volume lives"

// volumeAnonymous is why an anonymous volume is not copied (backupEntryForVolume).
const volumeAnonymous = "an anonymous volume has no name to restore it under"

// BackupFormatVersion is bumped when the layout changes in a way a reader must
// know about.
const BackupFormatVersion = 1

// ManifestFileName sits at the root of a backup.
const ManifestFileName = "manifest.json"

// PlanBackup turns an app's inventory into the copies that would make it.
//
// `volumeMountpoints` maps a compose volume name to where Docker actually keeps
// it. A volume with no entry is one the daemon could not place, and it is moved to
// the skipped list rather than copied from a guessed path -- a guess that happens
// to name an empty folder produces a backup that reports success and restores
// nothing.
func PlanBackup(app string, inventory []BackupEntry, volumeMountpoints map[string]string) BackupManifest {
	manifest := BackupManifest{
		FormatVersion: BackupFormatVersion,
		App:           app,
		Operations:    []BackupOperation{},
		Skipped:       []BackupEntry{},
	}

	// Binds are numbered rather than named after their path: a host path is
	// arbitrary, can collide once flattened, and can contain anything a destination
	// would rather it did not. The manifest carries the real path.
	bind := 0

	for _, entry := range inventory {
		if entry.Skip != "" {
			manifest.Skipped = append(manifest.Skipped, entry)
			continue
		}

		switch entry.Kind {
		case BackupKindCompose:
			manifest.Operations = append(manifest.Operations, BackupOperation{
				Kind: entry.Kind, Source: entry.Path,
				Destination: "compose/" + path.Base(entry.Path),
			})

		case BackupKindEnv:
			manifest.Operations = append(manifest.Operations, BackupOperation{
				Kind: entry.Kind, Source: entry.Path,
				Destination: "compose/" + path.Base(entry.Path),
			})

		case BackupKindVolume:
			mountpoint, known := volumeMountpoints[entry.Volume]
			if !known || mountpoint == "" {
				entry.Skip = volumeNotPlaced
				manifest.Skipped = append(manifest.Skipped, entry)
				continue
			}

			manifest.Operations = append(manifest.Operations, BackupOperation{
				Kind: entry.Kind, Source: mountpoint, Directory: true,
				Destination: "volumes/" + entry.Volume,
				Volume:      entry.Volume, Service: entry.Service, Target: entry.Target,
			})

		case BackupKindBind:
			bind++
			manifest.Operations = append(manifest.Operations, BackupOperation{
				Kind: entry.Kind, Source: entry.Path, Directory: true,
				Destination: fmt.Sprintf("binds/%d", bind),
				Service:     entry.Service, Target: entry.Target, Class: entry.Class,
				Exclude: entry.Exclude,
			})
		}
	}

	return manifest
}

// identity is what makes a copy in a backup and a place on this app the same
// thing. A volume is its name, which its destination already is. A bind is the
// service that mounts it and where in the container -- and, for a single file, the
// file's name -- never its number: the numbers are given out in order over the
// mounts the app had the day of the backup, so a mount added or dropped since
// moves every number after it, and a restore that paired binds/1 with whatever
// is binds/1 now emptied one folder to fill it with another's copy.
//
// A restore reads a bind's copy from where the manifest says it is, and a
// manifest can be edited: a bind that does not say where it is mounted, or whose
// copy is anywhere but binds/<n> (binds/<n>/<file> for a file), has no identity,
// "", and is nothing a restore can place.
func (o BackupOperation) identity() string {
	if o.Kind != BackupKindBind {
		return o.Destination
	}

	parts := strings.Split(o.Destination, "/")
	file := ""
	if !o.Directory && len(parts) == 3 {
		file, parts = parts[2], parts[:2]
	}
	if o.Target == "" || len(parts) != 2 || parts[0] != "binds" || o.Directory == (file != "") {
		return ""
	}
	if n, err := strconv.Atoi(parts[1]); err != nil || n < 1 {
		return ""
	}

	return strings.Join([]string{"bind", o.Service, o.Target, file}, "\x00")
}

// MarkBindFiles corrects the operations whose source turned out to be a single
// file rather than a folder.
//
// A bind mounts either, and the compose file does not say which -- `./php.ini` and
// `./config` look identical until something checks the disk. rclone needs to be
// told: a file copied as though it were a directory copies its whole parent, which
// on `/DATA/photos/one.jpg` means the entire photo library.
//
// `isFile` is passed in rather than called here so the planner stays testable
// without a filesystem.
func (m *BackupManifest) MarkBindFiles(isFile func(path string) bool) {
	for i, operation := range m.Operations {
		if operation.Kind != BackupKindBind {
			continue
		}

		if isFile(operation.Source) {
			m.Operations[i].Directory = false
			m.Operations[i].Destination = operation.Destination + "/" + path.Base(operation.Source)
		}
	}
}

// TotalBySource is what a plan addresses, deduplicated and sorted: two services
// mounting the same folder is one thing to copy, not two.
func (m *BackupManifest) TotalBySource() []string {
	seen := map[string]bool{}
	sources := []string{}

	for _, operation := range m.Operations {
		if seen[operation.Source] {
			continue
		}

		seen[operation.Source] = true
		sources = append(sources, operation.Source)
	}

	sort.Strings(sources)

	return sources
}

// RootFor is where one run of a backup goes on a destination.
//
// The app first, then the moment, so a destination holding several apps stays
// readable in a file browser and one app's history sits together. `stamp` is
// passed in rather than taken from the clock here: a plan that reads the clock
// cannot be tested, and the caller already knows when the run started.
func RootFor(app, stamp string) string {
	return backupFolderName(app) + "/" + backupFolderName(stamp)
}

// backupFolderName is the folder a name of RootFor is filed under on a destination.
func backupFolderName(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, "\\", "-")
	s = strings.ReplaceAll(s, ":", "-")

	return s
}
