package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCloneLeftOut(t *testing.T) {
	for target, left := range map[string]bool{
		"/var/lib/casaos/fleet": true, "/var/lib/casaos/tls": true,
		"/var/lib/casaos/docker_root": true, "/var/lib/casaos/set-aside": true,
		"/var/lib/casaos/db": false, "/etc/casaos": false,
		"/var/lib/casaos/telemetry.json": false, "/root/.config/rclone/rclone.conf": false,
		"/etc/samba/smb.casa.conf": false, "/var/lib/casaos/alerts.json": false,
	} {
		assert.Equal(t, left, cloneLeftOut(target) != "", target)
	}
}

func TestCloneLeftOutAtDataRoot(t *testing.T) { // DBPath = data root
	for _, name := range []string{"user-service.key", "local-storage.db", "local-storage.json", "btrfs.json", "snapraid.json", "snapraid.conf", "spindown.json"} {
		assert.NotEmpty(t, cloneLeftOut("/var/lib/casaos/"+name), name)
	}
}

func TestCloneLeftOutIgnoresManifestClass(t *testing.T) { // takes a path only: nothing of the manifest reaches it
	assert.NotEmpty(t, cloneLeftOut("/var/lib/casaos/fleet"))
}

func TestCloneKeptPaths(t *testing.T) {
	kept := cloneKeptPaths()
	for _, p := range []string{
		"/var/lib/casaos/db/user-service.key", "/var/lib/casaos/db/local-storage.db",
		"/var/lib/casaos/db/local-storage.db-wal", "/var/lib/casaos/db/local-storage.db-shm",
		"/var/lib/casaos/db/local-storage.json", "/var/lib/casaos/db/btrfs.json",
		"/var/lib/casaos/db/snapraid.json", "/var/lib/casaos/db/snapraid.conf", "/var/lib/casaos/db/spindown.json",
		"/etc/casaos/modules", "/etc/casaos/smb-discovery.conf",
	} {
		assert.Contains(t, kept, p)
	}
}

func TestSystemClassFollowsCloneLeftOut(t *testing.T) {
	assert.Equal(t, "identity", systemClass("/var/lib/casaos/user-service.key"))
	assert.Equal(t, "machine", systemClass("/var/lib/casaos/snapraid.conf"))
	assert.Equal(t, "machine", systemClass("/var/lib/casaos/set-aside"))
	assert.Equal(t, "config", systemClass("/var/lib/casaos/db"))
}
