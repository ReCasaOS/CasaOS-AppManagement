package service

import "errors"

// While a rebuild is open -- from its start to the closing of its report, a cut or a failure
// included -- nothing the box does by itself runs: the schedules restored from the old box are
// overdue and would go off at once, on apps half back, and a retention or a sync would then
// take away what is still good. Held as during an operating system upgrade: nothing runs and
// nothing is recorded, so what was skipped runs once when the report is closed.
//
// Not held: what somebody clicks on an app. A forced backup and a sync started by hand are
// refused: the first is a schedule's, the second can delete at the provider.

// ErrRebuildOpen is a start refused because a rebuild is open.
var ErrRebuildOpen = errors.New("a rebuild of this box is open: close its report first")

// rebuildHolds says whether a rebuild is open. One that cannot be read counts as open.
func rebuildHolds() bool {
	job, err := LoadRebuild()

	return job != nil || err != nil
}
