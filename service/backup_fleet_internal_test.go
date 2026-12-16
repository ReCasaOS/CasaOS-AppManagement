package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

func TestARestoredMasterIsSaidToBeAsOfTheBackup(t *testing.T) {
	was := fleetDir
	fleetDir = t.TempDir()
	t.Cleanup(func() { fleetDir = was })
	fleetOp := []BackupOperation{{Target: fleetDir, Directory: true}}

	// no fleet folder in what came back: nothing to say
	_, ok := masterCameBack([]BackupOperation{{Target: "/etc/casaos"}}, "2026-12-01T10-00-00Z")
	assert.Assert(t, !ok)

	// the folder came back without a master on: a member, or no role
	_, ok = masterCameBack(fleetOp, "2026-12-01T10-00-00Z")
	assert.Assert(t, !ok)
	assert.NilError(t, os.WriteFile(filepath.Join(fleetDir, "master.json"), []byte(`{"enabled":false}`), 0o600))
	_, ok = masterCameBack(fleetOp, "2026-12-01T10-00-00Z")
	assert.Assert(t, !ok)

	assert.NilError(t, os.WriteFile(filepath.Join(fleetDir, "master.json"), []byte(`{"enabled":true,"boxes":[]}`), 0o600))
	asOf, ok := masterCameBack(fleetOp, "2026-12-01T10-00-00Z")
	assert.Assert(t, ok)
	assert.Equal(t, asOf, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	assert.Assert(t, strings.Contains(masterAsOfNote(asOf), "as it was on 2026-12-01"))

	// a fleet folder empty at backup brought no master back: the one here stayed
	_, ok = masterCameBack([]BackupOperation{{Target: fleetDir, Directory: true, Empty: true}}, "2026-12-01T10-00-00Z")
	assert.Assert(t, !ok)

	// a stamp of another shape still gives the note, without a date
	asOf, ok = masterCameBack(fleetOp, "odd")
	assert.Assert(t, ok && asOf.IsZero())
	assert.Assert(t, strings.Contains(masterAsOfNote(asOf), "the day of this backup"))
}
