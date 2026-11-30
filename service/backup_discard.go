package service

import (
	"context"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// A run that fails half way leaves at the destination what it had copied, under its own
// stamp and without a manifest. Every list of runs (the restore window, a rebuild's check,
// the retention) reads that folder as a backup. Once the run has failed, what it wrote is
// deleted: in the repository or as the stamped copy, the way a retention deletes a run.

// runPurger is a destination that can delete one run: the router, and rclone alone.
type runPurger interface {
	Purge(ctx context.Context, destinationName, remotePath string) error
}

// trackedCopier is a copier that remembers whether anything was handed to it.
type trackedCopier struct {
	BackupCopier
	started bool
}

func (t *trackedCopier) CopyDirectory(ctx context.Context, source, destinationName, destinationPath string) error {
	t.started = true

	return t.BackupCopier.CopyDirectory(ctx, source, destinationName, destinationPath)
}

func (t *trackedCopier) CopyFile(ctx context.Context, source, destinationName, destinationPath string) error {
	t.started = true

	return t.BackupCopier.CopyFile(ctx, source, destinationName, destinationPath)
}

// how long the deletion of a failed run may take, cut off from the run's own end
const discardTimeout = 10 * time.Minute

// discardFailedRun deletes what a failed run wrote under root. A run that copied nothing
// deletes nothing: its stamp may be another run's. A failure here is only written down: the
// run's own failure is what is said.
func discardFailedRun(ctx context.Context, copier *trackedCopier, destination, root string) {
	purger, ok := copier.BackupCopier.(runPurger)
	if !copier.started || !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	if err := purger.Purge(ctx, destination, root); err != nil && !strings.Contains(err.Error(), "directory not found") {
		logger.Error("what a failed backup wrote could not be deleted", zap.Error(err), zap.String("destination", destination), zap.String("run", root))
	}
}
