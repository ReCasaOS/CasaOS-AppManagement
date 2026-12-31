package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"gotest.tools/v3/assert"
)

// blockedBox is a night whose update is blocked by the scan. The registry says `digest`, or
// fails with err, the update would write `target` (or cannot tell, targetErr), and the
// update records how often it was asked.
type blockedBox struct {
	asked     int
	digest    string
	err       error
	target    map[string]string
	targetErr error
	// what the registry publishes for a platform under a digest (stubPlatformManifests)
	platform map[string]string
}

func nightWithABlock(t *testing.T) *blockedBox {
	t.Helper()
	nightBox(t, nil)
	box := &blockedBox{digest: "sha256:aa", target: map[string]string{"app": "img:1"}}
	wasTarget := updateTargetImages
	updateTargetImages = func(context.Context, string) (map[string]string, error) { return box.target, box.targetErr }
	t.Cleanup(func() { updateTargetImages = wasTarget })
	setRuntimePathForTest(t)
	assert.NilError(t, os.WriteFile(filepath.Join(config.CommonInfo.RuntimePath, vulnScanURLFile), []byte("http://127.0.0.1:1"), 0o600))
	autoUpdateOne = func(context.Context, string) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
		box.asked++
		return codegen.ComposeAppUpdateRunAppStateBlocked, "the new version has 2 more critical vulnerabilities than the one installed",
			[]BlockedImage{{Service: "app", Image: "img:1", RepoDigests: []string{"img@sha256:aa"}, ID: "sha256:new", Current: 1, Candidate: 3}}
	}
	was := registryDigestOf
	registryDigestOf = func(string) (string, error) { return box.digest, box.err }
	t.Cleanup(func() { registryDigestOf = was })
	box.platform = map[string]string{}
	stubPlatformManifests(t, box.platform)
	host := platforms.DefaultSpec()
	servicesOn(t, &host)
	_, err := SetAppAutoUpdate("jellyfin", true, afternoon)
	assert.NilError(t, err)

	return box
}

var (
	nightOne = tonight.Add(time.Minute)
	nightTwo = tonight.AddDate(0, 0, 1).Add(time.Minute)
)

// A block is not a failure: the failures are not counted, the wait is not restarted, and
// what blocked the update is written.
func TestNightBlockedIsNotAFailure(t *testing.T) {
	nightWithABlock(t)
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	state.Failures["jellyfin"] = 1
	assert.NilError(t, writeAutoUpdate(state))

	RunDueAutoUpdates(context.Background(), nightOne)

	state, err = readAutoUpdate()
	assert.NilError(t, err)
	assert.Equal(t, state.Failures["jellyfin"], 1)
	assert.Equal(t, state.Seen["jellyfin"], nightOne)
	assert.Equal(t, len(state.Blocked["jellyfin"].Images), 1)
	assert.Assert(t, strings.Contains(state.Blocked["jellyfin"].Message, "2 more critical"))
	run := state.Runs[0].Apps[0]
	assert.Equal(t, run.State, codegen.ComposeAppUpdateRunAppStateBlocked)
	assert.Equal(t, len(*run.Blocked), 1)
	assert.Equal(t, (*run.Blocked)[0].Image, "img:1")
}

// The owner is told once; while the registry still publishes the blocked image the next
// nights do not try again, and say nothing.
func TestNightTellsABlockOnce(t *testing.T) {
	box := nightWithABlock(t)
	got := hear(t)

	RunDueAutoUpdates(context.Background(), nightOne)
	assert.Equal(t, len(*got), 1)
	assert.Equal(t, (*got)[0].name, "auto-update:night-end")
	assert.Equal(t, (*got)[0].properties["auto-update:blocked"], "jellyfin")

	RunDueAutoUpdates(context.Background(), nightTwo)
	assert.Equal(t, box.asked, 1)
	assert.Equal(t, len(*got), 1)
	view, err := AutoUpdate(nightTwo)
	assert.NilError(t, err)
	entry := view.Runs[0].Apps[0]
	assert.Equal(t, entry.State, codegen.ComposeAppUpdateRunAppStateBlocked)
	assert.Assert(t, strings.Contains(*entry.Message, "2 more critical"))
	assert.Equal(t, len(*entry.Blocked), 1)
}

func TestNightRetriesWhenRegistryMoved(t *testing.T) {
	box := nightWithABlock(t)
	RunDueAutoUpdates(context.Background(), nightOne)

	box.digest = "sha256:bb"
	RunDueAutoUpdates(context.Background(), nightTwo)
	assert.Equal(t, box.asked, 2)
}

// CasaOS#310: the index moved because another platform's image did; for this box the registry
// still publishes the very image that was blocked, and trying again would be refused again.
func TestNightWaitsWhenTheIndexMovedForAnotherPlatformOnly(t *testing.T) {
	box := nightWithABlock(t)
	RunDueAutoUpdates(context.Background(), nightOne)

	box.digest = "sha256:bb"
	box.platform[onThisBox("sha256:aa")] = "sha256:amd"
	box.platform[onThisBox("sha256:bb")] = "sha256:amd"
	RunDueAutoUpdates(context.Background(), nightTwo)
	assert.Equal(t, box.asked, 1)

	// this box's image moved too: the night tries
	box.platform[onThisBox("sha256:bb")] = "sha256:amd2"
	RunDueAutoUpdates(context.Background(), nightTwo.AddDate(0, 0, 1))
	assert.Equal(t, box.asked, 2)
}

// A service pulled for another platform (`platform:`) waits on that platform's image: its own
// moved, so the night tries, though this box's stayed the same.
func TestNightTriesWhenTheServicesOwnPlatformMoved(t *testing.T) {
	box := nightWithABlock(t)
	RunDueAutoUpdates(context.Background(), nightOne)

	riscv := ocispec.Platform{OS: "linux", Architecture: "riscv64"}
	servicesOn(t, &riscv)
	box.digest = "sha256:bb"
	box.platform[onThisBox("sha256:aa")] = "sha256:amd"
	box.platform[onThisBox("sha256:bb")] = "sha256:amd"
	box.platform["sha256:aa linux/riscv64"] = "sha256:rv"
	box.platform["sha256:bb linux/riscv64"] = "sha256:rv2"
	RunDueAutoUpdates(context.Background(), nightTwo)
	assert.Equal(t, box.asked, 2)
}

// The night compares the image compose pulls: for the service's `platform:`, else the project's
// DOCKER_DEFAULT_PLATFORM, else this box's.
func TestTheNightComparesThePlatformComposePullsFor(t *testing.T) {
	host := platforms.DefaultSpec()
	arm64 := ocispec.Platform{OS: "linux", Architecture: "arm64"}
	riscv := ocispec.Platform{OS: "linux", Architecture: "riscv64"}
	app := func(platform, fallback string) *ComposeApp {
		a := &ComposeApp{Services: types.Services{"app": {Name: "app", Image: "app:1", Platform: platform}}}
		if fallback != "" {
			a.Environment = types.Mapping{"DOCKER_DEFAULT_PLATFORM": fallback}
		}
		return a
	}
	assert.DeepEqual(t, pulledPlatform(app("", ""), ""), &host)
	assert.DeepEqual(t, pulledPlatform(app("", "linux/arm64"), "app"), &arm64)
	assert.DeepEqual(t, pulledPlatform(app("linux/riscv64", "linux/arm64"), ""), &riscv)
	assert.Assert(t, pulledPlatform(app("not a platform", ""), "app") == nil)
}

// onThisBox is the key stubPlatformManifests answers for a digest on this box's platform.
func onThisBox(digest string) string {
	host := platforms.DefaultSpec()
	return digest + " " + host.OS + "/" + host.Architecture
}

// The catalogue moved the app to another tag: the blocked one is still published as it was,
// but tonight's update would pull the new one, which nobody has scanned.
func TestNightRetriesWhenTheTargetTagMoved(t *testing.T) {
	box := nightWithABlock(t)
	RunDueAutoUpdates(context.Background(), nightOne)

	box.target = map[string]string{"app": "img:2"}
	RunDueAutoUpdates(context.Background(), nightTwo)
	assert.Equal(t, box.asked, 2)
}

func TestNightRetriesWhenTheTargetCannotBeRead(t *testing.T) {
	box := nightWithABlock(t)
	RunDueAutoUpdates(context.Background(), nightOne)

	box.targetErr = errors.New("the catalogue cannot be read")
	RunDueAutoUpdates(context.Background(), nightTwo)
	assert.Equal(t, box.asked, 2)
}

// A block stands on a check that can run: with the module gone, or the check off, the night
// tries the update and forgets the block.
func TestNightForgetsBlocksWithoutTheModule(t *testing.T) {
	for name, drop := range map[string]func(t *testing.T){
		"module removed": func(t *testing.T) {
			assert.NilError(t, os.Remove(filepath.Join(config.CommonInfo.RuntimePath, vulnScanURLFile)))
		},
		// written by hand: the switch itself forgets the blocks
		"check off": func(t *testing.T) {
			state, err := readAutoUpdate()
			assert.NilError(t, err)
			off := false
			state.ScanBeforeUpdate = &off
			assert.NilError(t, writeAutoUpdate(state))
		},
	} {
		t.Run(name, func(t *testing.T) {
			box := nightWithABlock(t)
			RunDueAutoUpdates(context.Background(), nightOne)
			state, err := readAutoUpdate()
			assert.NilError(t, err)
			assert.Equal(t, len(state.Blocked), 1)

			drop(t)
			autoUpdateOne = func(context.Context, string) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
				box.asked++
				return codegen.ComposeAppUpdateRunAppStateCurrent, "no update", nil
			}
			RunDueAutoUpdates(context.Background(), nightTwo)
			assert.Equal(t, box.asked, 2)
			state, err = readAutoUpdate()
			assert.NilError(t, err)
			assert.Equal(t, len(state.Blocked), 0)
		})
	}
}

// What an update would write, service by service: the catalogue's image where the update
// writes it, the app's own everywhere else.
func TestTargetImages(t *testing.T) {
	running := gateApp(map[string]string{"app": "app:1.1", "db": "db@sha256:aa", "cache": "cache:latest", "vpn": "vpn:3"})
	store := gateApp(map[string]string{"app": "app:1.2", "db": "db@sha256:bb", "cache": "cache:7"})

	assert.DeepEqual(t, targetImages(running, nil, store), map[string]string{
		"app": "app:1.2", "db": "db@sha256:bb", "cache": "cache:latest", "vpn": "vpn:3",
	})
	assert.DeepEqual(t, targetImages(running, nil, nil), map[string]string{
		"app": "app:1.1", "db": "db@sha256:aa", "cache": "cache:latest", "vpn": "vpn:3",
	})

	// `cache:${TAG}` with TAG=latest follows a stream as `cache:latest` does: a re-pull, and the
	// file keeps it
	written := gateApp(map[string]string{"cache": "cache:${TAG}"})
	assert.Equal(t, targetImages(running, written, store)["cache"], "cache:latest")
	// with a fixed version in the .env, the update writes the catalogue's
	fixed := gateApp(map[string]string{"cache": "cache:6"})
	assert.Equal(t, targetImages(fixed, written, store)["cache"], "cache:7")
}

// A registry that does not answer cannot say the image is the same: the night tries, and a
// block it finds again for the same image is not told again.
func TestNightRetriesWhenRegistryDoesNotAnswer(t *testing.T) {
	box := nightWithABlock(t)
	got := hear(t)
	RunDueAutoUpdates(context.Background(), nightOne)

	box.err = errors.New("registry unreachable")
	RunDueAutoUpdates(context.Background(), nightTwo)
	assert.Equal(t, box.asked, 2)
	assert.Equal(t, len(*got), 1)
}

func TestUpdatedClearsBlocked(t *testing.T) {
	box := nightWithABlock(t)
	RunDueAutoUpdates(context.Background(), nightOne)

	box.digest = "sha256:bb"
	autoUpdateOne = func(context.Context, string) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
		return codegen.ComposeAppUpdateRunAppStateUpdated, "", nil
	}
	RunDueAutoUpdates(context.Background(), nightTwo)

	state, err := readAutoUpdate()
	assert.NilError(t, err)
	assert.Equal(t, len(state.Blocked), 0)
}

// The check turned off, or the app turned off, leaves no block behind to hold the app.
func TestTurningOffForgetsTheBlock(t *testing.T) {
	nightWithABlock(t)
	RunDueAutoUpdates(context.Background(), nightOne)

	_, err := SetScanBeforeUpdate(false, nightTwo)
	assert.NilError(t, err)
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	assert.Equal(t, len(state.Blocked), 0)

	state.Blocked["jellyfin"] = blockedUpdate{Message: "x"}
	assert.NilError(t, writeAutoUpdate(state))
	_, err = SetAppAutoUpdate("jellyfin", false, nightTwo)
	assert.NilError(t, err)
	state, err = readAutoUpdate()
	assert.NilError(t, err)
	assert.Equal(t, len(state.Blocked), 0)
}

func TestScanBeforeUpdateDefaultsOn(t *testing.T) {
	nightBox(t, nil)
	assert.NilError(t, os.Remove(AutoUpdatePath))
	setRuntimePathForTest(t)
	assert.Assert(t, ScanBeforeUpdate())

	view, err := AutoUpdate(afternoon)
	assert.NilError(t, err)
	assert.Assert(t, view.ScanBeforeUpdate)
	assert.Assert(t, !view.ScanAvailable)

	assert.NilError(t, os.WriteFile(filepath.Join(config.CommonInfo.RuntimePath, vulnScanURLFile), []byte("http://127.0.0.1:1"), 0o600))
	view, err = SetScanBeforeUpdate(false, afternoon)
	assert.NilError(t, err)
	assert.Assert(t, !view.ScanBeforeUpdate && view.ScanAvailable)
	assert.Assert(t, !ScanBeforeUpdate())
}

// With the switch off, an update asks the scan nothing, whoever starts it.
func TestSwitchOffSkipsTheGate(t *testing.T) {
	r := newGateRig(t, blockedByTheScan())
	_, err := SetScanBeforeUpdate(false, afternoon)
	assert.NilError(t, err)
	heard := hearUpdate(t)

	err = r.app.pullAndApply(context.Background(), []byte(gatedNext), nil, true, copyNone)
	var blocked *UpdateBlockedError
	assert.Assert(t, !errors.As(err, &blocked), "%v", err)
	assert.Equal(t, r.checks(), 0)
	heard("docker:container:start-begin")
}

// A check that cannot read what the registry publishes for the box answers "no update" too
// (CasaOS#310). While the registry still publishes the image that was blocked, that answer
// lifts no block; once it publishes another, it does.
func TestNoUpdateKeepsABlockStillPublished(t *testing.T) {
	box := nightWithABlock(t)
	RunDueAutoUpdates(context.Background(), nightOne)

	autoUpdateCheck = func(context.Context, string) (bool, codegen.ComposeAppUpdateRunAppState, string) {
		return false, codegen.ComposeAppUpdateRunAppStateCurrent, ""
	}
	RunDueAutoUpdates(context.Background(), nightTwo)
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	assert.Equal(t, len(state.Blocked["jellyfin"].Images), 1)

	box.digest = "sha256:bb"
	RunDueAutoUpdates(context.Background(), nightTwo.AddDate(0, 0, 1))
	state, err = readAutoUpdate()
	assert.NilError(t, err)
	assert.Equal(t, len(state.Blocked), 0)
}

// A check that failed says nothing of the image: the block stays, and the night that finds
// the same block again does not tell it again.
func TestFailedCheckKeepsTheBlock(t *testing.T) {
	box := nightWithABlock(t)
	got := hear(t)
	RunDueAutoUpdates(context.Background(), nightOne)

	autoUpdateCheck = func(context.Context, string) (bool, codegen.ComposeAppUpdateRunAppState, string) {
		return false, codegen.ComposeAppUpdateRunAppStateFailed, "the apps cannot be listed"
	}
	RunDueAutoUpdates(context.Background(), nightTwo)
	state, err := readAutoUpdate()
	assert.NilError(t, err)
	assert.Equal(t, len(state.Blocked["jellyfin"].Images), 1)

	autoUpdateCheck = func(context.Context, string) (bool, codegen.ComposeAppUpdateRunAppState, string) { return true, "", "" }
	box.err = errors.New("registry unreachable")
	RunDueAutoUpdates(context.Background(), nightTwo.AddDate(0, 0, 1))
	assert.Equal(t, box.asked, 2)
	told := 0
	for _, e := range *got {
		if e.properties["auto-update:blocked"] != "" {
			told++
		}
	}
	assert.Equal(t, told, 1)
}

// What the owner dropped while the night ran is not written back by it.
func TestNightDoesNotKeepABlockTheOwnerJustDropped(t *testing.T) {
	for name, drop := range map[string]func(){
		"check off": func() { _, _ = SetScanBeforeUpdate(false, nightOne) },
		"app off":   func() { _, _ = SetAppAutoUpdate("jellyfin", false, nightOne) },
	} {
		t.Run(name, func(t *testing.T) {
			nightWithABlock(t)
			blockedOne := autoUpdateOne
			autoUpdateOne = func(ctx context.Context, app string) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
				drop()
				return blockedOne(ctx, app)
			}
			RunDueAutoUpdates(context.Background(), nightOne)

			state, err := readAutoUpdate()
			assert.NilError(t, err)
			assert.Equal(t, len(state.Blocked), 0)
		})
	}
}
