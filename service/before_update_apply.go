package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-Common/utils"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	units "github.com/docker/go-units"
	"go.uber.org/zap"
)

// beforeUpdatePolicy says whether an apply keeps a copy of the app's data first.
type beforeUpdatePolicy int

const (
	// copyNone: settings saves, git apps, apps on Podman, apps the owner updates without a copy
	copyNone beforeUpdatePolicy = iota
	// copyRequired: no room for the copy stops the update
	copyRequired
	// copyIfRoom: the owner said to update without a copy when there is no room
	copyIfRoom
)

var ErrNoRoomForCopy = errors.New("not enough room on the disk for the copy before the update")

// ErrCopyRoomUnknown is a copy whose size, or its disk's room, cannot be read: not a lack of room.
var ErrCopyRoomUnknown = errors.New("the room for the copy before the update cannot be told, so the app was not updated")

// beforeUpdatePolicy is the copy an update of the app takes. withoutCopy is the owner's
// "update without a copy if there is no room".
func (a *ComposeApp) beforeUpdatePolicy(withoutCopy bool) beforeUpdatePolicy {
	// shortcut: an app on Podman is updated without a copy, the grid says so; take one once the copy
	// knows Podman's volumes and its image names
	if UpdateWithoutCopy.Has(a.Name) || a.engine() == engine.Podman {
		return copyNone
	}
	// a git app file that cannot be read is still a git app's
	if _, err := loadGitApp(a.Name); !errors.Is(err, ErrGitAppNotFound) {
		return copyNone
	}
	if withoutCopy {
		return copyIfRoom
	}

	return copyRequired
}

// beforeUpdateVolumeMountpoints is where Docker keeps the named volumes, as a backup asks
// it. A var so a test answers without a daemon.
var beforeUpdateVolumeMountpoints = func(ctx context.Context, app string, names []string) map[string]string {
	return MyService.Docker().VolumeMountpoints(ctx, app, names)
}

// beforeUpdateCovered is what the copy takes and what it leaves out, named volumes placed
// where Docker keeps them, each path once (two services can mount the same one). A covered
// volume Docker cannot place is an error: a copy that leaves it out would put back an app
// without its data.
func (a *ComposeApp) beforeUpdateCovered(ctx context.Context) (covered, notCovered []BackupEntry, err error) {
	inventory, err := a.BackupInventoryHere()
	if err != nil {
		return nil, nil, err
	}
	covered, notCovered = beforeUpdateEntries(a.Name, inventory)

	wanted := []string{}
	for _, e := range covered {
		if e.Kind == BackupKindVolume {
			wanted = append(wanted, a.DockerVolumeName(e.Volume))
		}
	}
	mountpoints := map[string]string{}
	if len(wanted) > 0 {
		mountpoints = beforeUpdateVolumeMountpoints(ctx, a.Name, wanted)
	}

	seen := map[string]bool{}
	once := []BackupEntry{}
	for _, e := range covered {
		if e.Kind == BackupKindVolume {
			if e.Path = mountpoints[a.DockerVolumeName(e.Volume)]; e.Path == "" {
				return nil, nil, fmt.Errorf("Docker cannot say where the volume %q is", e.Volume)
			}
		}
		if !seen[e.Path] {
			seen[e.Path] = true
			once = append(once, e)
		}
	}
	covered, notCovered = settleBeforeUpdateCovered(a.Name, once, notCovered)

	return covered, notCovered, nil
}

// takeCopyBeforeUpdate stops the app and copies its data, when the policy asks for it and
// there is room. It runs after the pull and the gate, before anything is recreated. An
// ErrNoRoomForCopy or ErrCopyRoomUnknown comes before the app is stopped; any other error may come after, and the
// caller brings the app back up. A nil copy and nil error: no copy for this update.
func (a *ComposeApp) takeCopyBeforeUpdate(
	ctx context.Context, compose api.Compose, cli imageTagger, next *ComposeApp,
	policy beforeUpdatePolicy, images map[string]string, oldComposeFile string, before map[string][]byte,
) (*BeforeUpdateManifest, error) {
	if policy == copyNone {
		return nil, nil
	}

	// not a lack of room: the owner said to go on without a copy only for that
	covered, notCovered, err := a.beforeUpdateCovered(ctx)
	if err != nil {
		return nil, fmt.Errorf("the copy before the update cannot be made, so the app was not updated: %w", err)
	}

	room, err := a.beforeUpdateRoom(ctx, covered)
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrCopyRoomUnknown, err)
	} else if !room.Fits {
		err = fmt.Errorf("%w: %s needed, %s free on %s, %s must stay free", ErrNoRoomForCopy,
			units.HumanSize(float64(room.Need)), units.HumanSize(float64(room.Free)), room.Disk, units.HumanSize(float64(room.Keep)))
	}
	if err != nil {
		if policy == copyIfRoom {
			logger.Info("update without a copy, as the owner said", zap.Error(err), zap.String("app", a.Name))
			return nil, nil
		}
		return nil, err
	}

	// before the stop: a power cut from here brings back the files before the update
	paths := make([]string, 0, len(before))
	for p := range before {
		paths = append(paths, p)
	}
	a.noteInterrupted(interruptedNote{Phase: notePhaseCopy, Files: before, Images: images, Sums: sumsOnDisk(paths)})
	// Before the stop: a dashboard reached through this app hears nothing more until it is back,
	// and the card read "Unpacking the image" through the stop and the copy (CasaOS#307).
	PublishInstallStep(ctx, InstallStepCopy)
	if err := compose.Stop(ctx, a.Name, api.StopOptions{}); err != nil {
		// a stop that failed part-way may have put containers down: they come back with the rest
		return nil, fmt.Errorf("the app could not be stopped for the copy before the update: %w", err)
	}

	from, to := mainImage(a), mainImage(next)
	start := time.Now()
	// the first compose file is already the update's on disk: the copy keeps the one it replaces
	taken, err := takeBeforeUpdateCopy(ctx, cli, a, covered, notCovered, from, to, images, room.DropOldFirst, oldComposeFile)
	if errors.Is(err, errBeforeUpdateSumNotWritten) {
		return nil, fmt.Errorf("the app was not updated: %w", err)
	}
	if err != nil {
		return nil, fmt.Errorf("the copy before the update could not be made, so the app was not updated: %w", err)
	}

	// complete: a power cut from here starts the app as it is, the copy kept
	a.noteInterrupted(interruptedNote{Phase: notePhaseUpdate})

	// a tag that failed leaves the image to a prune, not the data: the update goes on
	if err := holdBeforeUpdateImages(ctx, cli, a.Name, images, taken.Stamp); err != nil {
		logger.Error("failed to hold the images of the copy before the update", zap.Error(err), zap.String("app", a.Name))
	}
	// the previous copy's tags go only now the new one is complete, and after its own: an image
	// the app still runs keeps a name, and Docker untags it instead of refusing (CasaOS#310). A
	// drop first released what it could already; what it could not goes now.
	if err := releaseStaleBeforeUpdateImages(ctx, cli, a.Name); err != nil {
		logger.Error("failed to release the image tags of the previous copy", zap.Error(err), zap.String("app", a.Name))
	}

	RecordAppEvent(a.Name, "copied-before-update", from, to,
		units.HumanSize(float64(taken.Bytes))+" in "+time.Since(start).Round(time.Second).String())

	return &taken, nil
}

// putCopyBackAfterUpdate stops the new version and puts the copy's data back. It is
// never cut short by the update's context: a folder half put back is worse than none.
func (a *ComposeApp) putCopyBackAfterUpdate(ctx context.Context, compose api.Compose, m *BeforeUpdateManifest) error {
	ctx = context.WithoutCancel(ctx)
	// a power cut from here runs the put back again
	a.noteInterrupted(interruptedNote{Phase: notePhasePutBack, Stamp: m.Stamp})
	if err := compose.Stop(ctx, a.Name, api.StopOptions{}); err != nil {
		return fmt.Errorf("the app's data could not be put back as it was before the update, the new version would not stop: %w", err)
	}
	if err := putBeforeUpdateDataBack(ctx, a, *m); err != nil {
		return fmt.Errorf("the app's data could not be put back as it was before the update, the copy is kept: %w", err)
	}
	RecordAppEvent(a.Name, "put-back-before-update", m.To, m.From, "")

	return nil
}

// beforeUpdateRoom is whether the covered entries fit beside the app's current copy. ctx stops
// the measure.
func (a *ComposeApp) beforeUpdateRoom(ctx context.Context, covered []BackupEntry) (beforeUpdateRoom, error) {
	// a covered link counts what it leads to, which is what the copy takes
	sizeOf := func(path string) (int64, error) {
		real, err := resolveAsFarAsItGoes(path)
		if err != nil {
			return 0, err
		}
		return dirSize(ctx, real)
	}
	oldCopy, _ := sizeOf(beforeUpdateDir(a.Name))
	return checkBeforeUpdateRoom(covered, oldCopy, sizeOf, diskOf)
}

// beforeUpdateRoomFor says whether the copy an update of the app would take fits on the disk,
// its size, and the disk's room, before an update. An app updated without a copy fits with 0
// bytes; a room that cannot be told does not fit and says why (Error): the owner is asked.
func beforeUpdateRoomFor(ctx context.Context, app *ComposeApp) codegen.BeforeUpdateRoom {
	if app.beforeUpdatePolicy(false) == copyNone {
		return codegen.BeforeUpdateRoom{Fits: true}
	}
	covered, _, err := app.beforeUpdateCovered(ctx)
	if err != nil {
		return codegen.BeforeUpdateRoom{Error: utils.Ptr(err.Error())}
	}
	room, err := app.beforeUpdateRoom(ctx, covered)
	if err != nil {
		return codegen.BeforeUpdateRoom{Error: utils.Ptr(err.Error())}
	}

	return codegen.BeforeUpdateRoom{Fits: room.Fits, Bytes: room.Need, Disk: &room.Disk, Free: &room.Free, Keep: &room.Keep}
}
