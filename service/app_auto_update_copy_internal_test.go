package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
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
		got := PlanUpdateAll(map[string]*ComposeApp{"web": r.app}, func(*ComposeApp) bool { return true },
			func(string) (*ComposeApp, error) { return nil, os.ErrNotExist })
		assert.Equal(t, len(got), 1)
		return got[0]
	}

	roomy := plan()
	assert.Assert(t, roomy.CopyRoom)
	assert.Equal(t, roomy.CopyBytes, int64(2)) // data/db reads "v1"

	diskOf = func(string) (string, int64, int64, error) { return "/DATA", 5 << 30, 100 << 30, nil }
	assert.Assert(t, !plan().CopyRoom)

	diskOf = func(string) (string, int64, int64, error) { return "", 0, 0, os.ErrPermission }
	assert.Assert(t, !plan().CopyRoom, "a size that cannot be told asks")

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
		return updateOutcome(r.app.pullAndApplyCopy(ctx, []byte(r.newCompose), nil, true, r.app.beforeUpdatePolicy(withoutCopy)))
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
