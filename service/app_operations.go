package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// One operation per app.
//
// Installs, updates, applies and backup holds each keep a marker of their own for their
// own readers, and none of them looks at the others': a settings save could land in the
// middle of a deployment that is switching the app's containers. This is the one place
// that refuses an overlap. The markers stay for what reads them.

// ErrAppBusy is the refusal, naming what holds the app. The API answers it with 409.
type ErrAppBusy struct {
	App     string
	Running string
}

func (e ErrAppBusy) Error() string {
	if e.Running == linkedBackupKind {
		return fmt.Sprintf("`%s` is busy: %s", e.App, linkedBusyReason)
	}

	return fmt.Sprintf("`%s` is busy: %s in progress", e.App, e.Running)
}

var appOperations = struct {
	sync.Mutex
	running map[string]string
	// marked is what runs on an app without holding it: see markInProgress
	marked map[string][]string
	// linkedTo is, for an app held as linkedBackupKind, the app whose copy it is stopped for
	linkedTo map[string]string
	// cleaning is set while a cleanup decides what is nobody's and deletes it: see beginCleanup
	cleaning bool
}{running: map[string]string{}, marked: map[string][]string{}, linkedTo: map[string]string{}}

// Begin claims app for an operation of the given kind, or refuses with ErrAppBusy. end
// releases it; calling it more than once is harmless.
func Begin(app, kind string) (end func(), err error) {
	appOperations.Lock()
	defer appOperations.Unlock()

	if running, ok := appOperations.running[app]; ok {
		return nil, ErrAppBusy{App: app, Running: running}
	}
	if appOperations.cleaning {
		return nil, ErrAppBusy{App: app, Running: "cleanup"}
	}
	appOperations.running[app] = kind

	var once sync.Once

	return func() {
		once.Do(func() {
			appOperations.Lock()
			defer appOperations.Unlock()
			delete(appOperations.running, app)
			delete(appOperations.linkedTo, app)
		})
	}, nil
}

// markInProgress says that an operation of the given kind runs on app, without claiming
// it: it never refuses, and it stops nothing else from running. done says it is over;
// calling it more than once is harmless.
//
// It is for what RunningOperations must list and Begin never sees. A backup copied from
// the running app, as asked or because the app answers DNS, takes no hold; nor does the
// box's own backup or restore, which hold services rather than an app; nor the retention
// that deletes old runs once a backup is written. The core reads the list before it
// updates the box, and the update stops app-management with whatever it is copying.
func markInProgress(app, kind string) (done func()) {
	appOperations.Lock()
	defer appOperations.Unlock()

	appOperations.marked[app] = append(appOperations.marked[app], kind)

	var once sync.Once

	return func() {
		once.Do(func() {
			appOperations.Lock()
			defer appOperations.Unlock()

			kinds := appOperations.marked[app]
			i := slices.Index(kinds, kind)
			if kinds = slices.Delete(kinds, i, i+1); len(kinds) == 0 {
				delete(appOperations.marked, app)
			} else {
				appOperations.marked[app] = kinds
			}
		})
	}
}

// beginCleanup claims the whole box for a cleanup, or refuses while anything runs on an
// app. Until end, Begin refuses every app: an install that started between the moment a
// cleanup read what the apps claim and the moment it deletes would lose the volume it was
// about to take back. end releases; calling it more than once is harmless.
func beginCleanup() (end func(), err error) {
	if DockerMoveBusy() || rebuildHolds() {
		return nil, ErrCleanupHeld{Reason: CleanupHeldBusy}
	}

	appOperations.Lock()
	defer appOperations.Unlock()

	if appOperations.cleaning || len(appOperations.running)+len(appOperations.marked) > 0 {
		return nil, ErrCleanupHeld{Reason: CleanupHeldBusy}
	}
	appOperations.cleaning = true

	var once sync.Once

	return func() {
		once.Do(func() {
			appOperations.Lock()
			defer appOperations.Unlock()
			appOperations.cleaning = false
		})
	}, nil
}

// cleanupHeld is CleanupHeldBusy while something runs that a cleanup must not cross, and
// empty otherwise. It claims nothing: a report reads it, a deletion calls beginCleanup.
func cleanupHeld() string {
	if DockerMoveBusy() || rebuildHolds() {
		return CleanupHeldBusy
	}

	appOperations.Lock()
	defer appOperations.Unlock()

	if appOperations.cleaning || len(appOperations.running)+len(appOperations.marked) > 0 {
		return CleanupHeldBusy
	}

	return ""
}

// DockerMoveBusy says whether Docker's data is being moved to another place. The move
// counts the images before and after, and stops Docker in between: nothing is deleted
// while it runs. The route that owns the mover sets it.
var DockerMoveBusy = func() bool { return false }

// AppOperation is one app something runs on, and the kind of operation it is.
type AppOperation struct {
	App  string
	Kind string
}

// RunningOperations lists what runs on the apps right now: what Begin holds, and what
// markInProgress says runs without a hold. One entry per app, the hold's kind over a mark's,
// sorted by app so that the same operations always read the same. Empty when nothing runs:
// the core asks before it updates the box by itself, and waits while anything is listed.
func RunningOperations() []AppOperation {
	appOperations.Lock()
	defer appOperations.Unlock()

	kinds := maps.Clone(appOperations.running)
	for app, marked := range appOperations.marked {
		if _, held := kinds[app]; !held {
			kinds[app] = marked[0]
		}
	}

	// an open rebuild is listed for as long as it is: the core's night update waits on this list
	if _, busy := kinds[SystemBackupName]; !busy && rebuildHolds() {
		kinds[SystemBackupName] = "rebuild"
	}

	operations := []AppOperation{}
	for _, app := range slices.Sorted(maps.Keys(kinds)) {
		operations = append(operations, AppOperation{App: app, Kind: kinds[app]})
	}

	return operations
}

// howOftenToAskAgain is the gap between two attempts at a held app. Short enough
// that a hold let go is picked up without anybody noticing, long enough to be
// nothing at all next to the operations it waits for.
const howOftenToAskAgain = 250 * time.Millisecond

// beginWaiting claims app like Begin, except that a hold somebody else has makes it
// wait for its turn instead of refusing. It gives up with that same refusal when
// patience runs out or ctx ends.
//
// Only an operation that can sensibly queue should use it. An install, an update or a
// settings save is the answer to somebody clicking, and a refusal they can read beats
// a request that hangs. A backup is the other kind: it was asked for by a timer, or
// the moment after an install whose hold is about to be let go, and nobody meant it to
// fail because it arrived a few seconds early.
func beginWaiting(ctx context.Context, app, kind string, patience time.Duration) (end func(), err error) {
	deadline := time.Now().Add(patience)
	waited := false

	for {
		end, err := Begin(app, kind)
		if err == nil {
			if waited {
				logger.Info("the app came free", zap.String("app", app), zap.String("for", kind))
			}

			return end, nil
		}

		var busy ErrAppBusy
		_ = errors.As(err, &busy)
		if !waited {
			waited = true

			logger.Info("waiting for the app to come free",
				zap.String("app", app), zap.String("for", kind), zap.String("held_by", busy.Running))
		}

		// an app stopped for another's copy comes free when that copy ends, however long it is:
		// its own backup is not lost for that, and has all its patience for what comes next
		if kind == "backup" && busy.Running == linkedBackupKind {
			deadline = time.Now().Add(patience)
		} else if time.Now().After(deadline) {
			return nil, err
		}

		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(howOftenToAskAgain):
		}
	}
}

// held reports whether an operation holds app: what Begin claimed and has not let go. A
// mark is no hold: what runs without one leaves the app's containers alone.
func held(app string) bool {
	appOperations.Lock()
	defer appOperations.Unlock()

	_, ok := appOperations.running[app]

	return ok
}

// busy reports whether anything runs on app, held or only marked -- a backup that copies
// it live included: what RunningOperations would list for it.
func busy(app string) bool {
	appOperations.Lock()
	defer appOperations.Unlock()

	_, ok := appOperations.running[app]

	return ok || len(appOperations.marked[app]) > 0
}

// handOver renames what holds app when an operation passes its hold to one it starts, so
// that a refusal names what really runs.
func handOver(app, kind string) {
	appOperations.Lock()
	defer appOperations.Unlock()

	if _, ok := appOperations.running[app]; ok {
		appOperations.running[app] = kind
	}
}

// appOperationRunning says whether an operation of this kind runs on app, held or marked:
// RunningOperations shows one kind per app, which can hide it.
func appOperationRunning(app, kind string) bool {
	appOperations.Lock()
	defer appOperations.Unlock()

	return appOperations.running[app] == kind || slices.Contains(appOperations.marked[app], kind)
}

// markedAs is the first of kinds that marks app (see markInProgress), "" when none does. What
// Begin holds is not a mark.
func markedAs(app string, kinds ...string) string {
	appOperations.Lock()
	defer appOperations.Unlock()

	for _, kind := range kinds {
		if slices.Contains(appOperations.marked[app], kind) {
			return kind
		}
	}

	return ""
}
