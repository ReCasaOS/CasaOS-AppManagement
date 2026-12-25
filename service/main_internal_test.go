package service

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A restore of the box sets files aside while it copies: no test does so in the host's own
// folder, which only root can write and which a real box uses.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "casaos-kept-")
	if err != nil {
		panic(err)
	}
	moduleKeptDir = filepath.Join(dir, "modules-kept")
	vmHandoffDir = filepath.Join(dir, "virt-definitions-restored")
	widgetHistoryRestoreEpoch = filepath.Join(dir, "stats", "widget-history-restore-epoch")
	// no link of the host's is followed, and nothing waits for an app to be ready
	BackupStopWithPath = filepath.Join(dir, "stop-with.json")
	linkedPatience, linkedSettle, linkedPoll = 50*time.Millisecond, 0, time.Millisecond
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
