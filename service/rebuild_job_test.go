package service

import (
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useRebuildFile gives a test a rebuild file of its own.
func useRebuildFile(t *testing.T) string {
	t.Helper()
	was := RebuildPath
	RebuildPath = filepath.Join(t.TempDir(), "rebuild.json")
	t.Cleanup(func() { RebuildPath = was })

	return RebuildPath
}

func TestRebuildIsNilWithoutAFile(t *testing.T) {
	useRebuildFile(t)
	job, err := LoadRebuild()
	assert.NoError(t, err)
	assert.Nil(t, job)
}

func TestRebuildRoundTrips(t *testing.T) {
	file := useRebuildFile(t)
	want := &Rebuild{
		Destination: "nas", BoxStamp: "2026-11-28T02-00-00Z", Phase: RebuildPhaseApps, Error: "why",
		Apps: []RebuildApp{{Name: "blog", Stamp: "2026-11-27T02-00-00Z", State: RebuildAppPartial, Reason: "r",
			Missing: []BackupOperation{{Source: "/DATA/x", Destination: "0"}}}},
		Paused: []RebuildPaused{{Kind: "sync", Name: "photos", Destination: "drive", Reason: "r"}},
		Shared: []string{"/DATA/Media"}, Abort: true, StartedAt: time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC),
	}
	require.NoError(t, saveRebuild(want))

	got, err := LoadRebuild()
	require.NoError(t, err)
	assert.Equal(t, want, got)
	info, err := os.Stat(file)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	require.NoError(t, removeRebuild())
	got, err = LoadRebuild()
	assert.NoError(t, err)
	assert.Nil(t, got)
	assert.NoError(t, removeRebuild(), "removing none is fine")
}

func TestAnUnreadableRebuildIsAnErrorNotNothing(t *testing.T) {
	file := useRebuildFile(t)
	require.NoError(t, os.WriteFile(file, []byte("{"), 0o600))
	job, err := LoadRebuild()
	assert.Error(t, err)
	assert.Nil(t, job)
}

func TestTheBoxBackupLeavesTheRebuildOut(t *testing.T) {
	was := systemDataRoot
	systemDataRoot = "/var/lib/casaos"
	t.Cleanup(func() { systemDataRoot = was })

	for _, name := range []string{"rebuild.json", "rebuild-destination.conf"} {
		assert.NotEmpty(t, systemExcludedReason(name), name)
	}
	entries, err := SystemBackupInventory(systemFS{
		List: func(dir string) ([]systemChild, error) {
			if dir == systemDataRoot {
				return []systemChild{{Name: "rebuild.json"}, {Name: "rebuild-destination.conf"}, {Name: "alerts.json"}}, nil
			}

			return nil, os.ErrNotExist
		},
		Size:   func(string) int64 { return 1 },
		Exists: func(string) bool { return false },
	})
	require.NoError(t, err)
	var planned []string
	for _, e := range entries {
		planned = append(planned, e.Path)
	}
	assert.Contains(t, planned, path.Join(systemDataRoot, "alerts.json"))
	assert.NotContains(t, planned, path.Join(systemDataRoot, "rebuild.json"))
	assert.NotContains(t, planned, path.Join(systemDataRoot, "rebuild-destination.conf"))
}

func TestApplyDataPathMovesTheRebuildFile(t *testing.T) {
	was, wasRoot := RebuildPath, systemDataRoot
	t.Cleanup(func() { ApplyDataPath(wasRoot); RebuildPath = was })
	ApplyDataPath("/data/casaos")
	assert.Equal(t, filepath.Join("/data/casaos", "rebuild.json"), RebuildPath)
}
