package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		"/etc/casaos/modules", "/etc/casaos/smb-discovery.conf", "/etc/casaos/local-storage.conf",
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

// keptBox points cloneKeptDir at a temp dir and returns a root for the paths to keep.
func keptBox(t *testing.T) string {
	was := cloneKeptDir
	root := t.TempDir()
	cloneKeptDir = filepath.Join(root, "clone-kept")
	t.Cleanup(func() { cloneKeptDir = was })

	return filepath.Join(root, "box")
}

func writeTo(t *testing.T, file, content string) {
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
	require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
}

func readFrom(t *testing.T, file string) string {
	b, err := os.ReadFile(file)
	require.NoError(t, err)

	return string(b)
}

func TestKeepAsideThenPutBack(t *testing.T) {
	box := keptBox(t)
	a, m := filepath.Join(box, "a"), filepath.Join(box, "m")
	writeTo(t, a, "mine")
	writeTo(t, filepath.Join(m, "x"), "x")
	require.NoError(t, keepAside([]string{a, m}))

	writeTo(t, a, "theirs")
	writeTo(t, filepath.Join(m, "y"), "y")
	require.NoError(t, putKeptBack())

	assert.Equal(t, "mine", readFrom(t, a))
	assert.Equal(t, "x", readFrom(t, filepath.Join(m, "x")))
	assert.NoFileExists(t, filepath.Join(m, "y"))
	assert.NoDirExists(t, cloneKeptDir)
}

func TestPutBackRemovesWhatWasAbsent(t *testing.T) {
	box := keptBox(t)
	b := filepath.Join(box, "b")
	require.NoError(t, keepAside([]string{b}))

	writeTo(t, b, "theirs")
	require.NoError(t, putKeptBack())

	assert.NoFileExists(t, b)
}

func TestKeepAsideDoesNotOverwrite(t *testing.T) {
	box := keptBox(t)
	a := filepath.Join(box, "a")
	writeTo(t, a, "mine")
	require.NoError(t, keepAside([]string{a}))

	writeTo(t, a, "theirs")
	require.NoError(t, keepAside([]string{a}))
	require.NoError(t, putKeptBack())

	assert.Equal(t, "mine", readFrom(t, a))
}

func TestPutBackWithoutKeptIsNothing(t *testing.T) {
	box := keptBox(t)
	a := filepath.Join(box, "a")
	writeTo(t, a, "theirs")

	require.NoError(t, putKeptBack())

	assert.Equal(t, "theirs", readFrom(t, a))
}

func TestKeepAsideCutBeforeListIsRedone(t *testing.T) {
	box := keptBox(t)
	a := filepath.Join(box, "a")
	writeTo(t, a, "mine")
	require.NoError(t, keepAside([]string{a}))
	require.NoError(t, os.Remove(filepath.Join(cloneKeptDir, "kept.json"))) // cut: copies there, no list

	writeTo(t, a, "mine, edited")
	require.NoError(t, keepAside([]string{a}))
	writeTo(t, a, "theirs")
	require.NoError(t, putKeptBack())

	assert.Equal(t, "mine, edited", readFrom(t, a))
}

func TestPutBackCutInTheMiddleIsFinished(t *testing.T) {
	box := keptBox(t)
	a, b := filepath.Join(box, "a"), filepath.Join(box, "b")
	writeTo(t, a, "mine")
	require.NoError(t, keepAside([]string{a, b}))

	writeTo(t, a, "theirs")
	writeTo(t, b, "theirs")
	require.NoError(t, os.Remove(a)) // cut: a removed, not yet copied back
	require.NoError(t, putKeptBack())
	assert.Equal(t, "mine", readFrom(t, a))
	assert.NoFileExists(t, b)
	assert.NoDirExists(t, cloneKeptDir)
}

func TestPutBackKeepsTheMode(t *testing.T) {
	box := keptBox(t)
	k := filepath.Join(box, "k")
	writeTo(t, k, "secret")
	require.NoError(t, os.Chmod(k, 0o600))
	require.NoError(t, keepAside([]string{k}))

	writeTo(t, k, "theirs")
	require.NoError(t, os.Chmod(k, 0o644))
	require.NoError(t, putKeptBack())

	info, err := os.Stat(k)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}
