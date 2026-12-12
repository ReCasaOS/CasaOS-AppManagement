package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/containerd/platforms"
	units "github.com/docker/go-units"
	"gotest.tools/v3/assert"
)

// noRoomTonight makes the update of every app end as one with no room for the copy.
func noRoomTonight(t *testing.T) *int {
	t.Helper()
	asked := 0
	autoUpdateOne = func(context.Context, string) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
		asked++
		return updateOutcome(nil, fmt.Errorf("%w: 3GB needed", ErrNoRoomForCopy))
	}
	return &asked
}

// A room that cannot be measured at night is a failure with its reason, never the "no room"
// alert (ReCasaOS/CasaOS#307); it counts towards the nights an app may fail in a row.
func TestANightThatCannotMeasureTheRoomFailsNotNoRoom(t *testing.T) {
	nightBox(t, nil)
	_, err := SetAppAutoUpdate("jellyfin", true, afternoon)
	assert.NilError(t, err)
	autoUpdateOne = func(context.Context, string) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
		return updateOutcome(nil, fmt.Errorf("%w: %w", ErrCopyRoomUnknown, os.ErrPermission))
	}
	got := hear(t)

	RunDueAutoUpdates(context.Background(), nightOne)

	state, err := readAutoUpdate()
	assert.NilError(t, err)
	entry := state.Runs[0].Apps[0]
	assert.Equal(t, entry.State, codegen.ComposeAppUpdateRunAppStateFailed)
	assert.Assert(t, strings.HasPrefix(*entry.Message, "the room for the copy before the update cannot be told"), *entry.Message)
	assert.Assert(t, strings.HasSuffix(*entry.Message, "permission denied"), *entry.Message)
	assert.Assert(t, !state.NoRoom["jellyfin"])
	assert.Equal(t, state.Failures["jellyfin"], 1)

	told := 0
	for _, event := range *got {
		if event.name == common.EventTypeAutoUpdateNightEnd.Name {
			told++
			assert.Equal(t, event.properties[common.PropertyTypeAutoUpdateFailed.Name], "jellyfin")
			assert.Equal(t, event.properties[common.PropertyTypeAutoUpdateNoRoom.Name], "")
		}
	}
	assert.Equal(t, told, 1)
}

func TestANightWithoutRoomLeavesTheAppAndSaysWhy(t *testing.T) {
	nightBox(t, nil)
	_, err := SetAppAutoUpdate("jellyfin", true, afternoon)
	assert.NilError(t, err)
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	state.Failures["jellyfin"] = 1
	assert.NilError(t, writeAutoUpdate(state))
	noRoomTonight(t)

	RunDueAutoUpdates(context.Background(), nightOne)

	state, err = readAutoUpdate()
	assert.NilError(t, err)
	entry := state.Runs[0].Apps[0]
	assert.Equal(t, entry.State, codegen.ComposeAppUpdateRunAppStateNoCopyRoom)
	assert.Equal(t, *entry.Message, "left as it is: not enough room for the copy before the update")
	assert.Equal(t, state.Failures["jellyfin"], 1)
	assert.Assert(t, state.NoRoom["jellyfin"])
	assert.DeepEqual(t, state.Apps, []string{"jellyfin"})
}

func TestTheFirstNightWithoutRoomIsAlertedOnce(t *testing.T) {
	nightBox(t, nil)
	_, err := SetAppAutoUpdate("jellyfin", true, afternoon)
	assert.NilError(t, err)
	got := hear(t)
	noRoomTonight(t)

	RunDueAutoUpdates(context.Background(), nightOne)
	RunDueAutoUpdates(context.Background(), nightTwo)
	assert.Equal(t, len(*got), 1)
	assert.Equal(t, (*got)[0].properties["auto-update:no-room"], "jellyfin")

	// a night with room updates it, and that is over
	autoUpdateOne = func(context.Context, string) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
		return updateOutcome(&BeforeUpdateManifest{Bytes: 2 << 30}, nil)
	}
	RunDueAutoUpdates(context.Background(), nightTwo.AddDate(0, 0, 1))
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	assert.Assert(t, !state.NoRoom["jellyfin"])
	assert.Equal(t, (*got)[1].properties["auto-update:no-room"], "")

	// told again when it comes back, and forgotten with the switch
	noRoomTonight(t)
	RunDueAutoUpdates(context.Background(), nightTwo.AddDate(0, 0, 2))
	assert.Equal(t, (*got)[2].properties["auto-update:no-room"], "jellyfin")
	_, err = SetAppAutoUpdate("jellyfin", false, nightTwo.AddDate(0, 0, 2))
	assert.NilError(t, err)
	state, err = readAutoUpdate()
	assert.NilError(t, err)
	assert.Equal(t, len(state.NoRoom), 0)
}

func TestARolledBackAppWaitsForANewerVersion(t *testing.T) {
	updated := nightBox(t, map[string]codegen.ComposeAppUpdateRunAppState{"jellyfin": codegen.ComposeAppUpdateRunAppStateUpdated})
	_, err := SetAppAutoUpdate("jellyfin", true, afternoon)
	assert.NilError(t, err)
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	state.RolledBackFrom["jellyfin"] = "jellyfin/jellyfin:10.10.3"
	assert.NilError(t, writeAutoUpdate(state))
	target := "jellyfin/jellyfin:10.10.3"
	was := updateTargetMainImage
	updateTargetMainImage = func(context.Context, string) (string, error) { return target, nil }
	t.Cleanup(func() { updateTargetMainImage = was })

	RunDueAutoUpdates(context.Background(), nightOne)
	assert.Equal(t, len(*updated), 0)
	state, err = readAutoUpdate()
	assert.NilError(t, err)
	entry := state.Runs[0].Apps[0]
	assert.Equal(t, entry.State, codegen.ComposeAppUpdateRunAppStateCurrent)
	assert.Equal(t, *entry.Message, "left at the version the owner went back to")
	assert.Equal(t, state.RolledBackFrom["jellyfin"], "jellyfin/jellyfin:10.10.3")

	target = "jellyfin/jellyfin:10.10.4"
	RunDueAutoUpdates(context.Background(), nightTwo)
	assert.DeepEqual(t, *updated, []string{"jellyfin"})
	state, err = readAutoUpdate()
	assert.NilError(t, err)
	_, kept := state.RolledBackFrom["jellyfin"]
	assert.Assert(t, !kept)
}

func TestAnUpdatedEntrySaysTheCopy(t *testing.T) {
	state, message, _ := updateOutcome(&BeforeUpdateManifest{Bytes: 3 << 30}, nil)
	assert.Equal(t, state, codegen.ComposeAppUpdateRunAppStateUpdated)
	assert.Equal(t, message, "copy before the update kept ("+units.HumanSize(float64(3<<30))+")")
	state, message, _ = updateOutcome(nil, nil)
	assert.Equal(t, state, codegen.ComposeAppUpdateRunAppStateUpdated)
	assert.Equal(t, message, "updated without a copy")

	// the night writes the same words
	nightBox(t, nil)
	_, err := SetAppAutoUpdate("jellyfin", true, afternoon)
	assert.NilError(t, err)
	autoUpdateOne = func(context.Context, string) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
		return updateOutcome(&BeforeUpdateManifest{Bytes: 3 << 30}, nil)
	}
	RunDueAutoUpdates(context.Background(), nightOne)
	night, err := readAutoUpdate()
	assert.NilError(t, err)
	assert.Equal(t, *night.Runs[0].Apps[0].Message, "copy before the update kept (3.221GB)")
}

func TestUpdateAllPlanSaysWhichAppsHaveNoRoom(t *testing.T) {
	r := newCopyRig(t)
	plan := func() codegen.ComposeAppUpdatePlanApp {
		t.Helper()
		got := PlanUpdateAll(context.Background(), map[string]*ComposeApp{"web": r.app}, func(*ComposeApp) bool { return true },
			func(string) (*ComposeApp, error) { return nil, os.ErrNotExist }, true)
		assert.Equal(t, len(got), 1)
		return got[0]
	}

	roomy := plan()
	assert.Assert(t, roomy.CopyRoom)
	assert.Equal(t, roomy.CopyBytes, int64(2)) // data/db reads "v1"

	diskOf = func(string) (string, int64, int64, error) { return "/DATA", 5 << 30, 100 << 30, nil }
	short := plan()
	assert.Assert(t, !short.CopyRoom)
	assert.Assert(t, short.Room != nil && short.Room.Error == nil, "%+v", short.Room)
	assert.Equal(t, *short.Room.Disk, "/DATA")
	assert.Equal(t, *short.Room.Free, int64(5<<30))
	assert.Equal(t, *short.Room.Keep, int64(5<<30))

	// a room that cannot be told asks too, and says why: never a lack of room
	diskOf = func(string) (string, int64, int64, error) { return "", 0, 0, os.ErrPermission }
	unknown := plan()
	assert.Assert(t, !unknown.CopyRoom)
	assert.Equal(t, unknown.CopyBytes, int64(0))
	assert.Assert(t, unknown.Room != nil && unknown.Room.Error != nil, "%+v", unknown.Room)
	assert.Assert(t, strings.Contains(*unknown.Room.Error, "permission denied"), *unknown.Room.Error)
	assert.Assert(t, unknown.Room.Free == nil)

	// an app the owner updates without a copy needs no room
	wasList := UpdateWithoutCopyPath
	t.Cleanup(func() { UpdateWithoutCopyPath = wasList })
	UpdateWithoutCopyPath = filepath.Join(t.TempDir(), "update-without-copy.json")
	assert.NilError(t, UpdateWithoutCopy.Set("web", true))
	none := plan()
	assert.Assert(t, none.CopyRoom)
	assert.Equal(t, none.CopyBytes, int64(0))
}

func TestUpdateAllUpdatesWithoutCopyOnlyTheAppsNamed(t *testing.T) {
	r := newCopyRig(t)
	diskOf = func(string) (string, int64, int64, error) { return "/DATA", 5 << 30, 100 << 30, nil }
	updateAll.run = nil
	t.Cleanup(func() { updateAll.run = nil })

	// a and b are the rig's one app, updated twice: no room for either
	_, err := StartUpdateAll([]string{"a", "b"}, []string{"b"}, func(ctx context.Context, _ string, withoutCopy bool) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
		copied, _, err := r.app.pullAndApplyCopy(ctx, []byte(r.newCompose), nil, true, r.app.beforeUpdatePolicy(withoutCopy))
		return updateOutcome(copied, err)
	})
	assert.NilError(t, err)
	run := awaitUpdateAll(t)

	assert.Equal(t, run.Apps[0].State, codegen.ComposeAppUpdateRunAppStateNoCopyRoom)
	assert.Equal(t, run.Apps[1].State, codegen.ComposeAppUpdateRunAppStateUpdated)
	assert.Equal(t, *run.Apps[1].Message, "updated without a copy")
	assert.Equal(t, r.read(t, r.composeFile), r.newCompose)
}

func awaitUpdateAll(t *testing.T) *codegen.ComposeAppUpdateRun {
	t.Helper()
	for range 500 {
		if run := CurrentUpdateAllRun(); run != nil && run.FinishedAt != nil {
			return run
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the run never finished")
	return nil
}

// A room that cannot be told is a failed update, with its reason: never "no room" in the run
// or the night's alert, and the app is never stopped for it.
func TestARoomThatCannotBeToldIsAFailureNotNoRoom(t *testing.T) {
	r := newCopyRig(t)
	diskOf = func(string) (string, int64, int64, error) { return "", 0, 0, os.ErrPermission }

	copied, _, err := r.app.pullAndApplyCopy(context.Background(), []byte(r.newCompose), nil, true, copyRequired)
	assert.Assert(t, errors.Is(err, ErrCopyRoomUnknown), "%v", err)
	assert.Assert(t, !errors.Is(err, ErrNoRoomForCopy), "%v", err)
	assert.Assert(t, errors.Is(err, os.ErrPermission), "%v", err)
	assert.Equal(t, r.compose.stops, 0)
	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)

	state, message, _ := updateOutcome(copied, err)
	assert.Equal(t, state, codegen.ComposeAppUpdateRunAppStateFailed)
	assert.Assert(t, strings.HasPrefix(message, "the room for the copy before the update cannot be told"), message)
}

// The night and the update of every app tell no room in their run: no app:update-error,
// which the core turns into a failed update.
func TestNoRoomInAWaitedUpdateIsNotAnError(t *testing.T) {
	r := newCopyRig(t)
	diskOf = func(string) (string, int64, int64, error) { return "/DATA", 5 << 30, 100 << 30, nil }
	withUpdateService(t)
	heard := hearUpdate(t)

	copied, err := r.app.UpdateNow(common.WithProperties(context.Background(), map[string]string{}), false)
	assert.Assert(t, errors.Is(err, ErrNoRoomForCopy), "%v", err)
	assert.Assert(t, copied == nil)

	// the error is published from a goroutine: give it the time to land
	time.Sleep(100 * time.Millisecond)
	events := heard(common.EventTypeAppUpdateBegin.Name, common.EventTypeAppUpdateEnd.Name)
	assert.DeepEqual(t, updateEventNames(events), []string{"app:update-begin", "app:update-end"})
}

// rolledBackNight is the night box with jellyfin turned on, rolled back from `from`, and an
// update whose main image is *target, published by the registry as *digest.
func rolledBackNight(t *testing.T, from string) (updated *[]string, target, digest *string) {
	updated, target, digest, _ = rolledBackNightOn(t, from)
	return updated, target, digest
}

// rolledBackNightOn is rolledBackNight that also says what the registry publishes for a platform
// under a digest (stubPlatformManifests).
func rolledBackNightOn(t *testing.T, from string) (updated *[]string, target, digest *string, platform map[string]string) {
	t.Helper()
	updated = nightBox(t, map[string]codegen.ComposeAppUpdateRunAppState{"jellyfin": codegen.ComposeAppUpdateRunAppStateUpdated})
	_, err := SetAppAutoUpdate("jellyfin", true, afternoon)
	assert.NilError(t, err)
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	state.RolledBackFrom["jellyfin"] = from
	assert.NilError(t, writeAutoUpdate(state))
	target, digest = new(string), new(string)
	wasTarget, wasDigest := updateTargetMainImage, registryDigestOf
	updateTargetMainImage = func(context.Context, string) (string, error) { return *target, nil }
	registryDigestOf = func(string) (string, error) { return *digest, nil }
	t.Cleanup(func() { updateTargetMainImage, registryDigestOf = wasTarget, wasDigest })
	platform = map[string]string{}
	stubPlatformManifests(t, platform)
	host := platforms.DefaultSpec()
	servicesOn(t, &host)
	return updated, target, digest, platform
}

// A floating tag is the same reference every night: what the registry publishes under it
// says whether it is still the version the owner left.
func TestAFloatingRolledBackAppWaitsForANewDigest(t *testing.T) {
	updated, target, digest := rolledBackNight(t, "x:latest@sha256:aa")
	*target, *digest = "x:latest", "sha256:aa"

	RunDueAutoUpdates(context.Background(), nightOne)
	assert.Equal(t, len(*updated), 0)

	*digest = "sha256:bb"
	RunDueAutoUpdates(context.Background(), nightTwo)
	assert.DeepEqual(t, *updated, []string{"jellyfin"})
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	_, kept := state.RolledBackFrom["jellyfin"]
	assert.Assert(t, !kept)
}

// CasaOS#310: the index moved because another platform's image did. For this box it is still the
// version the owner went back from, and the night leaves it.
func TestARolledBackAppWaitsWhenTheIndexMovedForAnotherPlatformOnly(t *testing.T) {
	updated, target, digest, platform := rolledBackNightOn(t, "x:latest@sha256:aa")
	*target, *digest = "x:latest", "sha256:bb"
	platform[onThisBox("sha256:aa")] = "sha256:amd"
	platform[onThisBox("sha256:bb")] = "sha256:amd"

	RunDueAutoUpdates(context.Background(), nightOne)
	assert.Equal(t, len(*updated), 0)

	platform[onThisBox("sha256:bb")] = "sha256:amd2"
	RunDueAutoUpdates(context.Background(), nightTwo)
	assert.DeepEqual(t, *updated, []string{"jellyfin"})
}

func TestAnEmptyRolledBackEntryIsNoEntry(t *testing.T) {
	updated, _, _ := rolledBackNight(t, "")
	RunDueAutoUpdates(context.Background(), nightOne)
	assert.DeepEqual(t, *updated, []string{"jellyfin"})
}

func TestTurningTheSwitchOffForgetsTheRollBack(t *testing.T) {
	rolledBackNight(t, "x:1")
	_, err := SetAppAutoUpdate("jellyfin", false, afternoon)
	assert.NilError(t, err)
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	assert.Equal(t, len(state.RolledBackFrom), 0)
}

// Only the owner's plan measures the copies: anyone else's is never a walk of every app's data.
func TestAPlanNotMeasuredMeasuresNothing(t *testing.T) {
	measured := 0
	was := planCopyRoom
	planCopyRoom = func(context.Context, *ComposeApp) codegen.BeforeUpdateRoom {
		measured++
		return codegen.BeforeUpdateRoom{Bytes: 9}
	}
	t.Cleanup(func() { planCopyRoom = was })
	apps := map[string]*ComposeApp{"beta": composeFor(t, "name: beta\nservices:\n  app:\n    image: beta:1\n")}
	available := func(*ComposeApp) bool { return true }
	noStore := func(string) (*ComposeApp, error) { return nil, os.ErrNotExist }

	plan := PlanUpdateAll(context.Background(), apps, available, noStore, false)
	assert.Equal(t, measured, 0)
	assert.Assert(t, plan[0].CopyRoom)
	assert.Equal(t, plan[0].CopyBytes, int64(0))
	assert.Assert(t, plan[0].Room == nil)

	plan = PlanUpdateAll(context.Background(), apps, available, noStore, true)
	assert.Equal(t, measured, 1)
	assert.Assert(t, !plan[0].CopyRoom)
}

// A closed tab stops the walk.
func TestACancelledMeasureStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := dirSize(ctx, t.TempDir())
	assert.ErrorIs(t, err, context.Canceled)
}
