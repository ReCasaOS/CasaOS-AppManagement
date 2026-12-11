package service

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/logstore"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"gotest.tools/v3/assert"
)

// updatedRig is the copy rig after an update that worked: the app runs sha256:new (published as
// app@sha256:aa) on data/db "v2", its copy holds "v1" and the image sha256:old. app is the
// updated app as the route loads it.
func updatedRig(t *testing.T) (copyRig, *ComposeApp) {
	t.Helper()
	r := newCopyRig(t)
	main := "x-casaos:\n  main: app\n"
	r.oldCompose += main
	r.newCompose += main
	assert.NilError(t, os.WriteFile(r.composeFile, []byte(r.oldCompose), 0o600))
	app, err := LoadComposeAppFromConfigFile("web", r.composeFile)
	assert.NilError(t, err)
	r.app = app

	assert.NilError(t, r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired))
	assert.Equal(t, r.read(t, r.db), "v2")

	// the update's container runs the new image; Docker answers an inspect by ID
	r.daemon.containers = []container.Summary{aContainer("web", "app", "sha256:new")}
	r.daemon.tags["sha256:new"], r.daemon.tags["sha256:old"] = "sha256:new", "sha256:old"
	r.daemon.digests = map[string][]string{"sha256:new": {"app@sha256:aa"}}
	r.compose.calls, r.compose.created = nil, nil

	updated, err := LoadComposeAppFromConfigFile("web", r.composeFile)
	assert.NilError(t, err)

	return r, updated
}

func createdOld(p *types.Project) bool {
	_, next := p.Services["app"].Environment["VERSION"]
	return !next
}

func rolledBackFrom(t *testing.T, app string) string {
	t.Helper()
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	return state.RolledBackFrom[app]
}

func TestTheOwnerGoesBackToTheVersionBefore(t *testing.T) {
	r, updated := updatedRig(t)

	assert.NilError(t, updated.RestoreBeforeUpdate(context.Background()))

	assert.Equal(t, r.read(t, r.db), "v1")
	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)
	assert.Equal(t, r.daemon.tags["app:latest"], "sha256:old")
	assert.DeepEqual(t, r.compose.calls, []string{"stop", "create old", "start"})
	assert.Assert(t, createdOld(r.compose.created[0]))
	// the night leaves the app while the update would bring back what it ran
	assert.Equal(t, rolledBackFrom(t, "web"), "app:latest@sha256:aa")
	// kept: going back twice uses the same copy
	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, m != nil)
}

func TestGoingBackTwiceUsesTheSameCopy(t *testing.T) {
	r, updated := updatedRig(t)
	assert.NilError(t, updated.RestoreBeforeUpdate(context.Background()))

	// the app runs the old image now, and writes on
	r.daemon.containers = []container.Summary{aContainer("web", "app", "sha256:old")}
	assert.NilError(t, os.WriteFile(r.db, []byte("v3"), 0o600))
	again, err := LoadComposeAppFromConfigFile("web", r.composeFile)
	assert.NilError(t, err)

	assert.NilError(t, again.RestoreBeforeUpdate(context.Background()))
	assert.Equal(t, r.read(t, r.db), "v1")
	// still the image the owner left, not the one the app ran the second time
	assert.Equal(t, rolledBackFrom(t, "web"), "app:latest@sha256:aa")
}

func TestARestoreOfABusyAppIsRefused(t *testing.T) {
	r, updated := updatedRig(t)
	end, err := Begin("web", "backup")
	assert.NilError(t, err)
	defer end()

	err = updated.RestoreBeforeUpdate(context.Background())
	assert.Assert(t, errors.As(err, new(ErrAppBusy)), "%v", err)

	assert.Equal(t, r.read(t, r.db), "v2")
	assert.Equal(t, r.read(t, r.composeFile), r.newCompose)
	assert.Equal(t, len(r.compose.calls), 0)
	assert.Equal(t, rolledBackFrom(t, "web"), "")
}

func TestARestoreWithoutACopyIsRefused(t *testing.T) {
	r := newCopyRig(t)
	err := r.app.RestoreBeforeUpdate(context.Background())
	assert.Assert(t, errors.Is(err, ErrNoCopyBeforeUpdate), "%v", err)
	assert.Equal(t, len(r.compose.calls), 0)
}

// An image the copy held that is gone: going back would start the new image on the old data.
func TestARestoreWithoutTheOldImageTouchesNothing(t *testing.T) {
	r, updated := updatedRig(t)
	delete(r.daemon.tags, "sha256:old")

	err := updated.RestoreBeforeUpdate(context.Background())
	assert.ErrorContains(t, err, "no longer on this box")
	assert.Equal(t, r.read(t, r.db), "v2")
	assert.Equal(t, len(r.compose.calls), 0)
}

// A folder that leads elsewhere since the copy: nothing is written, the app starts again as it is.
func TestARefusedRestoreStartsTheAppAsItIs(t *testing.T) {
	r, updated := updatedRig(t)
	moved := filepath.Join(appDataRoot, "web", "moved")
	assert.NilError(t, os.Rename(filepath.Dir(r.db), moved))
	assert.NilError(t, os.Symlink(moved, filepath.Dir(r.db)))

	err := updated.RestoreBeforeUpdate(context.Background())
	assert.ErrorContains(t, err, "left alone")
	assert.Equal(t, r.read(t, filepath.Join(moved, "db")), "v2")
	assert.Equal(t, r.read(t, r.composeFile), r.newCompose)
	assert.DeepEqual(t, r.compose.calls, []string{"stop", "create next", "start"})
	assert.Equal(t, rolledBackFrom(t, "web"), "")
}

func TestAnUninstallDropsTheCopy(t *testing.T) {
	r, _ := updatedRig(t)
	was := UpdateWithoutCopyPath
	UpdateWithoutCopyPath = filepath.Join(t.TempDir(), "update-without-copy.json")
	t.Cleanup(func() { UpdateWithoutCopyPath = was })
	assert.NilError(t, UpdateWithoutCopy.Set("web", true))
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	state.RolledBackFrom["web"], state.NoRoom["web"] = "app:latest", true
	assert.NilError(t, writeAutoUpdate(state))

	forgetBeforeUpdate(context.Background(), r.daemon, "web")

	_, statErr := os.Stat(beforeUpdateDir("web"))
	assert.Assert(t, os.IsNotExist(statErr), "the copy is still there")
	_, statErr = os.Stat(beforeUpdateSumPath("web"))
	assert.Assert(t, os.IsNotExist(statErr), "the copy's checksums are still there")
	for tag := range r.daemon.tags {
		assert.Assert(t, filepath.Dir(tag) != "recasaos-before-update", "tag %s kept", tag)
	}
	assert.Assert(t, !UpdateWithoutCopy.Has("web"))
	state, err = readAutoUpdate()
	assert.NilError(t, err)
	assert.Equal(t, len(state.RolledBackFrom)+len(state.NoRoom), 0)
}

// At start, a tag no complete copy holds goes; never forced.
func TestTheStartUntagsImagesNoCopyHolds(t *testing.T) {
	r, _ := updatedRig(t)
	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	kept := "recasaos-before-update/web:app-" + m.Stamp
	r.daemon.tags["recasaos-before-update/web:app-20250101T000000.000Z"] = "sha256:older"
	r.daemon.tags["recasaos-before-update/gone:app-20250101T000000.000Z"] = "sha256:gone"
	r.daemon.removed = nil

	releaseOrphanBeforeUpdateImages(context.Background(), r.daemon, []string{"web"})

	held := []string{}
	for tag := range r.daemon.tags {
		if filepath.Dir(tag) == "recasaos-before-update" {
			held = append(held, tag)
		}
	}
	assert.DeepEqual(t, held, []string{kept})
	for _, o := range r.daemon.removed {
		assert.Assert(t, !o.Force)
	}
}

// A Docker that lists no app is not a box with no app: no copy is swept for it.
func TestTheStartSweepsNothingWhenDockerListsNoApp(t *testing.T) {
	r, _ := updatedRig(t)
	was := ListComposeStacks
	t.Cleanup(func() { ListComposeStacks = was })
	ListComposeStacks = func(context.Context) ([]api.Stack, error) { return nil, nil }

	CleanBeforeUpdateCopies(context.Background())

	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, m != nil)
	_ = r
}

// A reference pinned by digest the owner went back from is the very one the update names.
func TestAPinnedRolledBackAppStaysWhileTheUpdateNamesIt(t *testing.T) {
	updated, target, _ := rolledBackNight(t, "x@sha256:aa")
	*target = "x@sha256:aa"

	RunDueAutoUpdates(context.Background(), nightOne)
	assert.Equal(t, len(*updated), 0)
}

// A later update that took no copy leaves the copy's To behind: the ref the owner leaves is the
// one the app runs.
func TestGoingBackNamesTheImageTheAppRunsNotTheCopysTo(t *testing.T) {
	r, updated := updatedRig(t)
	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	m.To = "app:1"
	text, err := stdjson.Marshal(m)
	assert.NilError(t, err)
	assert.NilError(t, os.WriteFile(filepath.Join(beforeUpdateDir("web"), beforeUpdateManifestFile), text, 0o600))
	// the copy as an update would have taken it: its checksums say this manifest
	saved := map[string][]byte{beforeUpdateManifestFile: text}
	for _, f := range m.Files {
		saved[f.Copy] = []byte(r.read(t, filepath.Join(beforeUpdateDir("web"), f.Copy)))
	}
	commit, err := stageBeforeUpdateSum(*m, saved)
	assert.NilError(t, err)
	assert.NilError(t, commit())

	assert.NilError(t, updated.RestoreBeforeUpdate(context.Background()))
	assert.Equal(t, rolledBackFrom(t, "web"), "app:latest@sha256:aa")
	_ = r
}

// updateWithoutCopy applies the rig's update again, under the policy set returns, after an
// update that took a copy: none is left, nor any tag of it.
func updateWithoutCopy(t *testing.T, set func(r copyRig) beforeUpdatePolicy) {
	t.Helper()
	r, _ := updatedRig(t)
	was := UpdateWithoutCopyPath
	UpdateWithoutCopyPath = filepath.Join(t.TempDir(), "update-without-copy.json")
	t.Cleanup(func() { UpdateWithoutCopyPath = was })
	withUpdateService(t)
	assert.NilError(t, os.WriteFile(r.composeFile, []byte(r.oldCompose), 0o600))
	app, err := LoadComposeAppFromConfigFile("web", r.composeFile)
	assert.NilError(t, err)
	r.app = app

	_, err = r.app.applyUpdate(context.Background(), []byte(r.newCompose), true, set(r), false)
	assert.NilError(t, err)

	_, statErr := os.Stat(beforeUpdateDir("web"))
	assert.Assert(t, os.IsNotExist(statErr), "the previous copy is still there")
	for tag := range r.daemon.tags {
		assert.Assert(t, filepath.Dir(tag) != "recasaos-before-update", "tag %s kept", tag)
	}
}

// An update applied without a copy leaves no copy behind: a later go-back would skip it.
func TestAnUpdateOnTheOwnersListDropsThePreviousCopy(t *testing.T) {
	updateWithoutCopy(t, func(r copyRig) beforeUpdatePolicy {
		assert.NilError(t, UpdateWithoutCopy.Set("web", true))
		return r.app.beforeUpdatePolicy(false)
	})
}

func TestAnUpdateWithNoRoomThatGoesOnDropsThePreviousCopy(t *testing.T) {
	updateWithoutCopy(t, func(copyRig) beforeUpdatePolicy {
		// under the 5 GiB that must stay free, even once the old copy is dropped
		diskOf = func(string) (string, int64, int64, error) { return "/DATA", 4 << 30, 100 << 30, nil }
		return copyIfRoom
	})
}

// A stop that failed part-way may have put containers down: the app is brought up again.
func TestAGoBackWhoseStopFailsStartsTheAppAgain(t *testing.T) {
	r, updated := updatedRig(t)
	r.compose.stopErr = errors.New("timeout")

	err := updated.RestoreBeforeUpdate(context.Background())
	assert.ErrorContains(t, err, "timeout")
	assert.DeepEqual(t, r.compose.calls, []string{"stop", "create next", "start"})
	assert.Equal(t, r.read(t, r.db), "v2")
}

// The app the route loaded before the go-back held it may be stale: the one on disk is used.
func TestAGoBackUsesTheAppOnDisk(t *testing.T) {
	r, _ := updatedRig(t)
	moved := filepath.Join(appDataRoot, "web", "moved")
	assert.NilError(t, os.Rename(filepath.Dir(r.db), moved))
	assert.NilError(t, os.Symlink(moved, filepath.Dir(r.db)))

	// r.app is the app as it was before the update
	err := r.app.RestoreBeforeUpdate(context.Background())
	assert.ErrorContains(t, err, "left alone")
	assert.DeepEqual(t, r.compose.calls, []string{"stop", "create next", "start"})
}

// An app with no container: the image its tag points at says the digest.
func TestAGoBackWithNoContainerNamesTheDigest(t *testing.T) {
	r, updated := updatedRig(t)
	r.daemon.containers = nil
	delete(r.daemon.tags, "sha256:new")
	r.daemon.digests = map[string][]string{"app:latest": {"app@sha256:aa"}}

	assert.NilError(t, updated.RestoreBeforeUpdate(context.Background()))
	assert.Equal(t, rolledBackFrom(t, "web"), "app:latest@sha256:aa")
}

// A put back that fails part-way leaves the app stopped and the night as it was, and says so.
func TestAGoBackThatFailsPartWayLeavesTheAppStopped(t *testing.T) {
	r, updated := updatedRig(t)
	store := openLogs(t)
	wasCopy := copyTreeInto
	t.Cleanup(func() { copyTreeInto = wasCopy })
	copyTreeInto = func(ctx context.Context, src, dst string, dir int, name string) error {
		if dst == filepath.Dir(r.db) {
			return errors.New("disk full")
		}
		return wasCopy(ctx, src, dst, dir, name)
	}

	assert.NilError(t, updated.StartRestoreBeforeUpdate(context.Background()))
	untilIdle(t, "web")

	assert.DeepEqual(t, r.compose.calls, []string{"stop"})
	assert.Equal(t, rolledBackFrom(t, "web"), "")
	events, err := store.Events(logstore.EventQuery{Apps: []string{"web"}, Kinds: []string{"went-back-before-update-failed"}})
	assert.NilError(t, err)
	assert.Equal(t, len(events), 1)
	assert.Assert(t, strings.Contains(events[0].Detail, "disk full"), events[0].Detail)
}

// Docker lists some apps: an installed app it does not list keeps its copy, a mid-swap one too.
func TestTheStartKeepsTheCopiesOfAppsDockerDoesNotList(t *testing.T) {
	updatedRig(t)
	was, wasRemoved := ListComposeStacks, appRemoved
	t.Cleanup(func() { ListComposeStacks, appRemoved = was, wasRemoved })
	ListComposeStacks = func(context.Context) ([]api.Stack, error) { return []api.Stack{{ID: "other"}}, nil }
	appRemoved = func(app string) bool { return app == "gone" }
	// "mid" stopped in the middle of its swap: only its complete new copy is there
	for _, app := range []string{"mid", "gone"} {
		m, err := readBeforeUpdateCopy("web")
		assert.NilError(t, err)
		m.App = app
		text, err := stdjson.Marshal(m)
		assert.NilError(t, err)
		dir := beforeUpdateDir(app)
		if app == "mid" {
			dir += ".new"
		}
		assert.NilError(t, os.MkdirAll(dir, 0o700))
		assert.NilError(t, os.WriteFile(filepath.Join(dir, beforeUpdateManifestFile), text, 0o600))
	}

	CleanBeforeUpdateCopies(context.Background())

	for app, kept := range map[string]bool{"web": true, "mid": true, "gone": false} {
		m, err := readBeforeUpdateCopy(app)
		assert.NilError(t, err)
		assert.Equal(t, m != nil, kept, app)
	}
}

// Another app runs the new image under the same tag: the tag cannot go back, and the old data
// would start on the new image. Refused before anything is stopped, at once for the route.
func TestAGoBackIsRefusedWhileAnotherAppRunsTheNewImage(t *testing.T) {
	r, updated := updatedRig(t)
	r.daemon.containers = append(r.daemon.containers, aContainer("other", "app", "sha256:new"))

	err := updated.RestoreBeforeUpdate(context.Background())
	var held ErrImageHeldByOtherApp
	assert.Assert(t, errors.As(err, &held), "%v", err)
	assert.ErrorContains(t, err, "app:latest is also run by other: stop or update it first")

	err = updated.StartRestoreBeforeUpdate(context.Background())
	assert.Assert(t, errors.As(err, &held), "%v", err)
	untilIdle(t, "web")

	assert.Equal(t, len(r.compose.calls), 0)
	assert.Equal(t, r.read(t, r.db), "v2")
	assert.Equal(t, r.read(t, r.composeFile), r.newCompose)
	assert.Equal(t, r.daemon.tags["app:latest"], "sha256:new")
	assert.Equal(t, rolledBackFrom(t, "web"), "")
}
