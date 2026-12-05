package service

import (
	"os"
	"path/filepath"
	"testing"

	"gotest.tools/v3/assert"
)

func fleetFiles(t *testing.T, files map[string]string) {
	t.Helper()
	was := fleetDir
	fleetDir = t.TempDir()
	t.Cleanup(func() { fleetDir = was })
	for name, body := range files {
		assert.NilError(t, os.WriteFile(filepath.Join(fleetDir, name), []byte(body), 0o600))
	}
}

func tailscaleEntry(t *testing.T) BackupEntry {
	t.Helper()
	entries, err := SystemBackupInventory(boxFS(map[string][]systemChild{systemDataRoot: {}}, nil))
	assert.NilError(t, err)
	e, ok := entryFor(entries, tailscaleStatePath)
	assert.Assert(t, ok, "the fixed list holds Tailscale's state")

	return e
}

func TestInventoryTakesTailscaleStateOnARelay(t *testing.T) {
	fleetFiles(t, map[string]string{"relay.json": `{"relay":"https://relay.example","fleet_id":"f","secret":"s"}`})
	e := tailscaleEntry(t)
	assert.Equal(t, e.Skip, "")
	assert.Equal(t, e.Class, "identity")
}

func TestInventoryTakesTailscaleStateWithAMemberOfARelay(t *testing.T) {
	fleetFiles(t, map[string]string{"member.json": `{"relay":"https://relay.example"}`})
	assert.Equal(t, tailscaleEntry(t).Skip, "")
}

func TestInventorySkipsTailscaleStateOffAnyRelay(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"no fleet files":          nil,
		"member without a relay":  {"member.json": `{"relay":""}`},
		"relay file unreadable":   {"relay.json": `{not json`},
		"relay file with no name": {"relay.json": `{"relay":""}`},
	} {
		fleetFiles(t, files)
		assert.Equal(t, tailscaleEntry(t).Skip, "this Tailscale is not a fleet's", name)
	}
}

func TestInventorySaysTailscaleStateIsAbsent(t *testing.T) {
	fleetFiles(t, map[string]string{"relay.json": `{"relay":"https://relay.example"}`})
	fs := boxFS(map[string][]systemChild{systemDataRoot: {}}, nil)
	fs.Exists = func(p string) bool { return p != tailscaleStatePath }
	entries, err := SystemBackupInventory(fs)
	assert.NilError(t, err)
	e, _ := entryFor(entries, tailscaleStatePath)
	assert.Equal(t, e.Skip, "not present on this box")
}

func TestCloneLeavesTailscaleState(t *testing.T) {
	assert.Equal(t, cloneLeftOut(tailscaleStatePath), "this box's place on a relay's private network")
	assert.Equal(t, systemClass(tailscaleStatePath), "identity")
}

func TestTailscaleStateIsRestorableAndSecret(t *testing.T) {
	assert.Assert(t, systemRestorable(tailscaleStatePath))
	assert.Assert(t, tightened(tailscaleStatePath))
}
