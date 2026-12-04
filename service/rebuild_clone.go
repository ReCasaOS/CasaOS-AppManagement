package service

import (
	"path"
	"strings"
)

// What a clone of another box leaves as this box's own. The rule: a file that
// describes this machine's disks, network interfaces or installed modules, or
// that makes this box this box, stays; anything else is copied.
//
//	/var/lib/casaos/fleet, tls           identity: this box's place in a fleet, its certificates
//	/var/lib/casaos/docker_root          machine: where Docker keeps its data on these disks
//	/var/lib/casaos/set-aside            machine: what LocalStorage moved out of a merge mount
//	                                     point on these disks (service/v2/set_aside.go)
//	<DBPath>/user-service.key            identity: signs this box's sessions
//	<DBPath>/local-storage.db, .json,    machine: the disks, merges and spin-down of these
//	  btrfs.json, snapraid.json/.conf,   disks (LocalStorage)
//	  spindown.json
//	/etc/casaos/modules                  machine: the modules installed on this box
//	/etc/casaos/smb-discovery.conf       machine: the network interfaces Samba is told to use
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
	kept := []string{"/etc/casaos/modules", "/etc/casaos/smb-discovery.conf"}
	for _, f := range cloneDBFiles {
		kept = append(kept, path.Join(systemDataRoot, "db", f.name))
	}

	return kept
}
