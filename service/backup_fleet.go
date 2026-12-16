package service

import (
	stdjson "encoding/json"
	"os"
	"path/filepath"
	"time"
)

// backupStampLayout is how a backup run names its folder (backup_scheduler.go).
const backupStampLayout = "2006-01-02T15-04-05Z"

// masterCameBack says whether a restore put this box's fleet folder back with a
// master role on, and the day of the backup: the master's list of boxes is the
// one of that day, so a box removed since may be back in it, one added since
// missing, and one given a new code since refused.
func masterCameBack(restored []BackupOperation, stamp string) (time.Time, bool) {
	back := false
	for _, op := range restored {
		// a folder empty at backup brought no master back: what is there now stayed
		if filepath.Clean(op.Target) == filepath.Clean(fleetDir) && !op.Empty {
			back = true
		}
	}
	if !back {
		return time.Time{}, false
	}
	raw, err := os.ReadFile(filepath.Join(fleetDir, "master.json"))
	if err != nil {
		return time.Time{}, false
	}
	var m struct {
		Enabled bool `json:"enabled"`
	}
	if stdjson.Unmarshal(raw, &m) != nil || !m.Enabled {
		return time.Time{}, false
	}
	asOf, err := time.Parse(backupStampLayout, stamp)
	if err != nil {
		// still a master as of some day: the note says so without a date
		return time.Time{}, true
	}

	return asOf, true
}

// masterAsOfNote is the sentence the rebuild shows when the master came back.
func masterAsOfNote(asOf time.Time) string {
	day := "the day of this backup"
	if !asOf.IsZero() {
		day = asOf.UTC().Format("2006-01-02")
	}

	return "this box is a fleet's master again, with its list of boxes as it was on " + day +
		": check the list on the Fleet page (a box removed since may be back, a box added since is missing, a box given a new code since needs one again)"
}
