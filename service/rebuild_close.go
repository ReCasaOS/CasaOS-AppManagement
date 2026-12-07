package service

import (
	"errors"
	"io/fs"
	"os"
	"slices"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/restic"
)

// Closing the report lets the box's own tasks run again, except those that would do harm
// on what the rebuild left: they are switched off, and the owner switches them on again.

// rebuildUnderWay is a rebuild whose report cannot be closed yet.
var rebuildUnderWay = errors.New("the rebuild is under way")

// pausePlan is what closing would switch off. job is nil for a document nobody can read:
// nothing says what came back, so everything is.
func pausePlan(job *Rebuild, lister backupLister, destinations func() ([]string, error)) ([]RebuildPaused, error) {
	paused := []RebuildPaused{}

	tasks, err := SyncTasks()
	if err != nil {
		return nil, err
	}
	for _, task := range tasks {
		if task.Enabled {
			paused = append(paused, RebuildPaused{
				Kind: "sync", Name: task.Name, Destination: task.Destination,
				Reason: "a folder that is only half back can delete files at the provider",
			})
		}
	}

	schedules, err := BackupSchedules()
	if err != nil {
		return nil, err
	}
	clone := cloneClosing(job)
	known, err := destinations()
	if err != nil {
		return nil, err
	}
	states := map[string]string{}
	if job != nil {
		for _, app := range job.Apps {
			states[app.Name] = app.State
		}
		if !job.BoxDone {
			states[SystemBackupName] = RebuildAppFailed
		}
	}
	unusable := map[string]string{}
	whyNot := func(destination string) string {
		if why, seen := unusable[destination]; seen {
			return why
		}
		why := ""
		if !slices.Contains(known, destination) {
			why = "the destination is not set up here"
		} else if names, err := lister.Runs(destination, ""); err != nil {
			why = "the destination cannot be reached"
		} else if slices.Contains(names, restic.RepositoryFolder) {
			// listed only when its key is not held: backups would go there as plain copies
			why = "its repository needs the password"
		}
		unusable[destination] = why

		return why
	}
	for _, schedule := range schedules {
		if !schedule.Enabled {
			continue
		}
		why := ""
		switch state, inRebuild := states[schedule.App]; {
		case job == nil:
			why = "the rebuild cannot be read, so nothing says what came back"
		case clone:
			why = cloneOffReason
		case inRebuild && state != RebuildAppDone:
			why = "it did not come back whole"
		default:
			why = whyNot(schedule.Destination)
		}
		if why != "" {
			paused = append(paused, RebuildPaused{Kind: "backup", Name: schedule.App, Destination: schedule.Destination, Reason: why})
		}
	}

	// restic checks have no switch of their own: they follow the destinations, and only read
	if clone {
		verification, err := GetVerificationSchedule()
		if err != nil {
			return nil, err
		}
		if verification.Enabled {
			paused = append(paused, RebuildPaused{Kind: "verification", Name: "verification", Reason: cloneOffReason})
		}
	}

	return paused, nil
}

// cloneClosing is whether the closing is a clone's. A job nobody can read is not taken for
// one: it may be a plain rebuild's, and a marker there would silence the checks of its own
// destinations for good.
func cloneClosing(job *Rebuild) bool {
	return job != nil && job.Mode == RebuildModeClone
}

// closable is the rebuild there is to close; nil with no error for one nobody can read.
func closable() (*Rebuild, error) {
	job, err := LoadRebuild()
	if err != nil {
		if _, statErr := os.Stat(RebuildPath); errors.Is(statErr, fs.ErrNotExist) {
			return nil, err
		}

		return nil, nil
	}
	if job == nil {
		return nil, ErrNoRebuild
	}
	if job.Phase == RebuildPhaseBox || job.Phase == RebuildPhaseApps {
		return nil, rebuildUnderWay
	}

	return job, nil
}

// PlannedPauses is what closing would switch off. It writes nothing.
func PlannedPauses(lister backupLister, destinations func() ([]string, error)) ([]RebuildPaused, error) {
	job, err := closable()
	if err != nil {
		return nil, err
	}

	return pausePlan(job, lister, destinations)
}

// CloseRebuild switches off what would do harm, then removes the rebuild. When a switch
// cannot be written the rebuild stays: everything is still held.
func CloseRebuild(lister backupLister, destinations func() ([]string, error)) ([]RebuildPaused, error) {
	rebuildRunLock.Lock()
	defer rebuildRunLock.Unlock()

	// the tasks stay held until this box's own files are back
	if keptPending() {
		return nil, ErrKeptPending
	}
	job, err := closable()
	if err != nil {
		return nil, err
	}
	paused, err := pausePlan(job, lister, destinations)
	if err != nil {
		return nil, err
	}
	schedules, err := BackupSchedules()
	if err != nil {
		return nil, err
	}

	tasks, err := SyncTasks()
	if err != nil {
		return nil, err
	}
	for _, task := range tasks {
		if !task.Enabled {
			continue
		}
		if err := updateSyncTask(task.ID, func(task *SyncTask) { task.Enabled = false }); err != nil {
			return nil, err
		}
	}
	if err := switchOffSchedules(paused); err != nil {
		return nil, err
	}
	if cloneClosing(job) {
		if err := switchOffVerification(paused); err != nil {
			return nil, err
		}
		// the marker comes before the job goes: a clone without it would not guard its destinations
		if err := writeCloneMarker(schedules, job.Destination); err != nil {
			return nil, err
		}
	}

	if err := os.Remove(rebuildDestinationPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// the definitions of the old box's VMs: put back by now, or said in the report
	if err := os.RemoveAll(vmHandoffDir); err != nil {
		return nil, err
	}

	return paused, removeRebuild()
}

func switchOffSchedules(paused []RebuildPaused) error {
	backupScheduleLock.Lock()
	defer backupScheduleLock.Unlock()

	schedules, err := readSchedules()
	if err != nil {
		return err
	}
	changed := false
	for i, schedule := range schedules {
		if slices.ContainsFunc(paused, func(p RebuildPaused) bool {
			return p.Kind == "backup" && p.Name == schedule.App && p.Destination == schedule.Destination
		}) {
			schedules[i].Enabled, changed = false, true
		}
	}
	if !changed {
		return nil
	}

	return writeSchedules(schedules)
}

func switchOffVerification(paused []RebuildPaused) error {
	if !slices.ContainsFunc(paused, func(p RebuildPaused) bool { return p.Kind == "verification" }) {
		return nil
	}
	verification, err := GetVerificationSchedule()
	if err != nil {
		return err
	}
	verification.Enabled = false

	return SetVerificationSchedule(verification)
}
