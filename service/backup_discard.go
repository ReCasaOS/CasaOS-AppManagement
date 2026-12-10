package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/backupfilter"
)

// A run that fails half way leaves at the destination what it had copied, under its own
// stamp and without a manifest. Every list of runs (the restore window, a rebuild's check,
// the retention) reads that folder as a backup. Once the run has failed, what it wrote is
// deleted: in the repository or as the stamped copy, the way a retention deletes a run.
//
// Only a folder the run made is deleted. A stamp is a time to the second, and two runs of
// one app to one destination can be given the same one (a click and a tick in the same
// second): one at a time is let through, and a folder that was there before the first copy
// is somebody else's.

// runPurger is a destination that can delete one run: the router, and rclone alone.
type runPurger interface {
	Purge(ctx context.Context, destinationName, remotePath string) error
}

// ErrStampInUse is a run refused because another one runs under the same app, destination
// and stamp.
var ErrStampInUse = errors.New("another backup of this app to this destination runs under the same name: try again in a second")

var runningStamps = struct {
	sync.Mutex
	held map[string]bool
}{held: map[string]bool{}}

// claimStamp lets one run at a time use a folder of a destination.
func claimStamp(app, destination, stamp string) (release func(), err error) {
	key := destination + "\x00" + RootFor(app, stamp)

	runningStamps.Lock()
	defer runningStamps.Unlock()
	if runningStamps.held[key] {
		return nil, ErrStampInUse
	}
	runningStamps.held[key] = true

	return func() {
		runningStamps.Lock()
		defer runningStamps.Unlock()
		delete(runningStamps.held, key)
	}, nil
}

// trackedCopier is a copier that remembers whether anything was handed to it, and whether
// the run's folder was at the destination before that.
type trackedCopier struct {
	BackupCopier
	destination, app, stamp string
	started, existed        bool
}

func newTrackedCopier(copier BackupCopier, destination, app, stamp string) *trackedCopier {
	return &trackedCopier{BackupCopier: copier, destination: destination, app: app, stamp: stamp}
}

// before the first copy: is the run's folder there already? Not knowing counts as yes.
func (t *trackedCopier) begin() {
	if t.started {
		return
	}
	t.started = true
	lister, ok := t.BackupCopier.(backupLister)
	if !ok {
		t.existed = true
		return
	}
	stamps, err := lister.Runs(t.destination, t.app)
	switch {
	case err != nil:
		// an app with no folder there yet is the one answer that says no
		t.existed = !strings.Contains(err.Error(), "directory not found")
	default:
		t.existed = slices.Contains(stamps, t.stamp)
	}
}

// FiltersExcluded is the wrapped copier's: see backupfilter.
func (t *trackedCopier) FiltersExcluded() bool { return backupfilter.Supported(t.BackupCopier) }

func (t *trackedCopier) CopyDirectory(ctx context.Context, source, destinationName, destinationPath string) error {
	t.begin()

	return t.BackupCopier.CopyDirectory(ctx, source, destinationName, destinationPath)
}

func (t *trackedCopier) CopyFile(ctx context.Context, source, destinationName, destinationPath string) error {
	t.begin()

	return t.BackupCopier.CopyFile(ctx, source, destinationName, destinationPath)
}

// how long the deletion of a failed run may take
const discardTimeout = 10 * time.Minute

// discardFailedRun deletes what a failed run wrote, when it made the folder. A failure here
// is only written down: the run's own failure is what is said.
func discardFailedRun(copier *trackedCopier) {
	purger, ok := copier.BackupCopier.(runPurger)
	if !copier.started || copier.existed || !ok {
		return
	}
	// a context of its own: the run's carries its progress reports and may be stopped
	ctx, cancel := context.WithTimeout(context.Background(), discardTimeout)
	defer cancel()
	root := RootFor(copier.app, copier.stamp)
	if err := purger.Purge(ctx, copier.destination, root); err != nil && !strings.Contains(err.Error(), "directory not found") {
		logger.Error("what a failed backup wrote could not be deleted", zap.Error(err), zap.String("destination", copier.destination), zap.String("run", root))
	}
}
