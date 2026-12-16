package service

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/constants"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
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

// fleetKeptDir holds this box's fleet files while a restore puts the backup's in
// their place, to be put back when the backup's are older (fleetGen).
var fleetKeptDir = filepath.Join(constants.DefaultDataPath, "fleet-kept")

// fleetNewerHere says why a restore left the fleet files as they were.
const fleetNewerHere = "the fleet changed master after this backup, and this box took part: the backup's files would make it follow, or be, a master that is no more"

// fleetGen is how many changes of master the fleet files in dir have seen: the
// higher gen of master.json and member.json (the core counts them); 0 for files
// of a core that does not count, or none.
func fleetGen(dir string) int {
	gen := 0
	for _, name := range []string{"master.json", "member.json"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var f struct {
			Gen int `json:"gen"`
		}
		if stdjson.Unmarshal(raw, &f) == nil && f.Gen > gen {
			gen = f.Gen
		}
	}

	return gen
}

// dropKept removes copies no longer needed: the list first, as putKeptBackFrom
// does. A list left behind would have the next start put the copies back over
// the files now in place: that is an error; copies left without a list are not.
func dropKept(dir string) error {
	if err := os.Remove(keptListIn(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		logger.Error("the fleet files kept aside could not be removed", zap.Error(err))
	}

	return nil
}

// keepFleetAside copies this box's fleet files aside before a restore puts the
// backup's in their place, when they have seen a change of master: their gen,
// 0 when nothing was kept.
func keepFleetAside() (int, error) {
	// copies a cut restore left are this box's own: back first, so that the gen below is theirs
	if err := putKeptBackFrom(fleetKeptDir); err != nil {
		return 0, fmt.Errorf("putting this box's fleet files back from a restore cut short: %w", err)
	}
	gen := fleetGen(fleetDir)
	if gen == 0 {
		return 0, nil
	}
	if err := keepAsideIn(fleetKeptDir, []string{fleetDir}); err != nil {
		return 0, fmt.Errorf("keeping this box's fleet files aside: %w", err)
	}

	return gen, nil
}

// settleFleet ends what keepFleetAside began: this box's files go back when the
// restored ones have seen fewer changes of master (kept), or when the restore
// failed; else the copies go.
func settleFleet(genHere int, restoreErr error) (kept bool, err error) {
	if restoreErr == nil && fleetGen(fleetDir) >= genHere {
		if err := dropKept(fleetKeptDir); err != nil {
			return false, fmt.Errorf("dropping the copy of this box's older fleet files: %w", err)
		}

		return false, nil
	}
	if err := putKeptBackFrom(fleetKeptDir); err != nil {
		return false, fmt.Errorf("putting this box's fleet files back: %w", err)
	}

	return true, nil
}
