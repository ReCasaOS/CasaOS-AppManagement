package restic

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/backupfilter"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
)

// legacy is the rclone side of the nine calls: the stamped copies.
type legacy interface {
	CopyDirectory(ctx context.Context, source, destinationName, destinationPath string) error
	CopyFile(ctx context.Context, source, destinationName, destinationPath string) error
	RestoreDirectory(ctx context.Context, destinationName, remotePath, hostPath string) error
	RestoreFile(ctx context.Context, destinationName, remotePath, hostPath string) error
	Fetch(ctx context.Context, destinationName, remotePath string) ([]byte, error)
	Runs(destinationName, appPath string) ([]string, error)
	Purge(ctx context.Context, destinationName, remotePath string) error
	List(ctx context.Context, destinationName, remotePath, sub string) ([]rclone.File, error)
	CopyBack(ctx context.Context, destinationName, remotePath, sub, hostPath string) error
}

// Router answers a backup's nine calls. The copies go where the destination keeps
// its backups now -- restic where it is switched to it, rclone everywhere else.
// What is read goes to both while the box holds the key of a repository there: the
// stamped copies a destination held before it was switched, and the repository it
// keeps after it was switched back, stay listed, restorable and subject to the
// schedule's retention, which counts them as the one set of runs they are.
//
// It carries the rclone client along, so the calls that are not about the bytes of
// a backup -- listing destinations, checking one, creating one -- reach rclone
// unchanged.
type Router struct {
	*rclone.Client
	Restic *Engine

	legacy legacy
	// ready refuses a copy to a destination whose drive is gone or full (CasaOS#280); nil asks nothing
	ready func(name string, writing bool) error
}

// NewRouter is the engine every backup call goes through.
func NewRouter() *Router {
	client := rclone.NewClient()

	return &Router{Client: client, Restic: New(), legacy: client, ready: client.DriveReady}
}

// isNotFound is rclone saying a folder is not there: for an app that only has runs
// in the repository, the stamped side has no folder of its name.
func isNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "directory not found")
}

// FiltersExcluded says the folder calls leave out what the context says (backupfilter):
// the repository always does, the stamped copies when their client does.
func (r *Router) FiltersExcluded() bool { return backupfilter.Supported(r.legacy) }

func (r *Router) CopyDirectory(ctx context.Context, source, destinationName, destinationPath string) error {
	return r.watched(ctx, destinationName, func(ctx context.Context) error {
		if r.Restic.Enabled(destinationName) {
			return r.Restic.CopyDirectory(ctx, source, destinationName, destinationPath)
		}

		return r.legacy.CopyDirectory(ctx, source, destinationName, destinationPath)
	})
}

func (r *Router) CopyFile(ctx context.Context, source, destinationName, destinationPath string) error {
	return r.watched(ctx, destinationName, func(ctx context.Context) error {
		if r.Restic.Enabled(destinationName) {
			return r.Restic.CopyFile(ctx, source, destinationName, destinationPath)
		}

		return r.legacy.CopyFile(ctx, source, destinationName, destinationPath)
	})
}

// The repository is asked first, and the stamped copies only when it holds nothing
// at that path: a run lives in one of the two, its stamp is a time. Any other answer
// of the repository is its own and is not covered up by a second try.

func (r *Router) RestoreDirectory(ctx context.Context, destinationName, remotePath, hostPath string) error {
	if r.Restic.Held(destinationName) {
		err := r.Restic.RestoreDirectory(ctx, destinationName, remotePath, hostPath)
		if !errors.Is(err, ErrNothingHeld) {
			return err
		}
	}

	return r.legacy.RestoreDirectory(ctx, destinationName, remotePath, hostPath)
}

// RestoreKeptFolder restores a folder the manifest marks empty, from the repository
// alone, and says whether it did. A repository keeps what such a folder held,
// sub-folders and links, and restores it as a mirror. With nothing under it, or a
// path that was itself a link, there is nothing to restore from (restic deletes
// nothing for the first and refuses the second): it says no. A stamped copy keeps
// nothing of such a folder and is not asked: some destinations read an absent
// folder as an empty one, and the mirror would clear what is there now.
func (r *Router) RestoreKeptFolder(ctx context.Context, destinationName, remotePath, hostPath string) (bool, error) {
	if !r.Restic.Held(destinationName) {
		return false, nil
	}

	snap, err := r.Restic.find(ctx, destinationName, remotePath)
	if errors.Is(err, ErrNothingHeld) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	// what sits under the folder, and the path itself only when it is not a folder
	nodes, err := r.Restic.ls(ctx, destinationName, snap.ID, snap.Paths[0])
	if err != nil {
		return false, err
	}
	if len(nodes) == 0 || nodes[0].Path == snap.Paths[0] {
		return false, nil
	}

	return true, r.Restic.RestoreDirectory(ctx, destinationName, remotePath, hostPath)
}

func (r *Router) RestoreFile(ctx context.Context, destinationName, remotePath, hostPath string) error {
	if r.Restic.Held(destinationName) {
		err := r.Restic.RestoreFile(ctx, destinationName, remotePath, hostPath)
		if !errors.Is(err, ErrNothingHeld) {
			return err
		}
	}

	return r.legacy.RestoreFile(ctx, destinationName, remotePath, hostPath)
}

// List and CopyBack follow the same rule as the restores: the repository first, the
// stamped copies when it holds nothing at that path.

func (r *Router) List(ctx context.Context, destinationName, remotePath, sub string) ([]rclone.File, error) {
	if r.Restic.Held(destinationName) {
		files, err := r.Restic.List(ctx, destinationName, remotePath, sub)
		if !errors.Is(err, ErrNothingHeld) {
			return files, err
		}
	}

	return r.legacy.List(ctx, destinationName, remotePath, sub)
}

func (r *Router) CopyBack(ctx context.Context, destinationName, remotePath, sub, hostPath string) error {
	if r.Restic.Held(destinationName) {
		err := r.Restic.CopyBack(ctx, destinationName, remotePath, sub, hostPath)
		if !errors.Is(err, ErrNothingHeld) {
			return err
		}
	}

	return r.legacy.CopyBack(ctx, destinationName, remotePath, sub, hostPath)
}

func (r *Router) Fetch(ctx context.Context, destinationName, remotePath string) ([]byte, error) {
	if r.Restic.Held(destinationName) {
		content, err := r.Restic.Fetch(ctx, destinationName, remotePath)
		if !errors.Is(err, ErrNothingHeld) {
			return content, err
		}
	}

	return r.legacy.Fetch(ctx, destinationName, remotePath)
}

// Runs lists the apps a destination holds backups of, or an app's runs by stamp:
// those of the repository and the stamped copies together.
func (r *Router) Runs(destinationName, appPath string) ([]string, error) {
	return r.Listing(destinationName)(appPath)
}

// Listing is Runs for one destination that reads the repository's snapshots once, on
// the first question: restic reads the whole repository each time (CasaOS#421). It
// does not see what changes afterwards, so it is for one pass over a destination.
func (r *Router) Listing(destinationName string) func(appPath string) ([]string, error) {
	if !r.Restic.Held(destinationName) {
		return func(appPath string) ([]string, error) { return r.legacy.Runs(destinationName, appPath) }
	}

	all := sync.OnceValues(func() ([]snapshot, error) { return r.Restic.listed(destinationName) })

	return func(appPath string) ([]string, error) {
		snapshots, err := all()
		if err != nil {
			return nil, err
		}

		return r.withStamped(destinationName, appPath, runNames(snapshots, appPath))
	}
}

// withStamped adds the stamped copies to what the repository lists.
func (r *Router) withStamped(destinationName, appPath string, inRepository []string) ([]string, error) {
	stamped, err := r.legacy.Runs(destinationName, appPath)
	if err != nil && !isNotFound(err) {
		return nil, err
	}

	seen := map[string]bool{}
	names := []string{}
	for _, name := range append(inRepository, stamped...) {
		// the repository's own folder sits among the apps and is not one
		if seen[name] || (appPath == "" && name == RepositoryFolder) {
			continue
		}

		seen[name] = true
		names = append(names, name)
	}
	sort.Strings(names)

	return names, nil
}

// Purge deletes one run, from the repository if it is there and otherwise as the
// stamped copy it is.
func (r *Router) Purge(ctx context.Context, destinationName, remotePath string) error {
	if err := r.driveReady(destinationName, false); err != nil {
		return err
	}
	if r.Restic.Held(destinationName) {
		forgotten, err := r.Restic.forget(ctx, destinationName, remotePath)
		if err != nil {
			return err
		}
		if forgotten {
			return nil
		}

		// a run neither side holds was deleted already: that is not an error here
		if err := r.legacy.Purge(ctx, destinationName, remotePath); err != nil && !isNotFound(err) {
			return err
		}

		return nil
	}

	return r.legacy.Purge(ctx, destinationName, remotePath)
}

// driveReady asks ready, when there is one.
func (r *Router) driveReady(name string, writing bool) error {
	if r.ready == nil {
		return nil
	}

	return r.ready(name, writing)
}

// driveWatch is how often a copy asks again whether its drive is still there.
var driveWatch = 2 * time.Second

// watched runs copy once its drive is there, and stops it as soon as that drive goes. Asked only
// before it, a copy that outlives an unplugged drive goes on in the folder left on the system disk:
// rclone makes the missing folders again (seen with a lazy unmount). What landed in the seconds
// between two looks stays there; the error says so.
func (r *Router) watched(ctx context.Context, name string, copy func(context.Context) error) error {
	if err := r.driveReady(name, true); err != nil {
		return err
	}
	if r.ready == nil {
		return copy(ctx)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var gone atomic.Pointer[error]
	go func() {
		ticker := time.NewTicker(driveWatch)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := r.ready(name, false); err != nil {
					gone.Store(&err)
					cancel()
					return
				}
			}
		}
	}()

	err := copy(ctx)
	if lost := gone.Load(); lost != nil {
		return fmt.Errorf("the copy was stopped: %w. What was copied in the last seconds may be in that folder on the system disk", *lost)
	}

	return err
}
