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
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/docker"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"
	"gotest.tools/v3/assert"
)

const (
	newDigest   = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	otherDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// checkRig is the app of the gate's tests before any pull: its tag and its container are on
// sha256:old, and its registry publishes sha256:new, which a pull by digest brings.
func checkRig(t *testing.T, answer func(current, candidate string) (imageComparison, error)) *gateRig {
	t.Helper()
	useUpdateChecksFile(t)
	r := newGateRig(t, nil)
	r.daemon.tags["app:latest"] = "sha256:old"
	r.daemon.dockerRules = true
	wasPull, wasCompare, wasDigest := pullForCheck, compareWithModule, registryDigestOf
	t.Cleanup(func() {
		pullForCheck, compareWithModule, registryDigestOf = wasPull, wasCompare, wasDigest
		forgetUpdateCheck("web")
	})
	registryDigestOf = func(string) (string, error) { return newDigest, nil }
	pullForCheck = func(_ context.Context, _ engine.Engine, ref string) error {
		assert.Assert(t, strings.Contains(ref, "@"), "a pull by tag moves the tag: %s", ref)
		r.daemon.tags[ref] = "sha256:new"
		return nil
	}
	compareWithModule = func(_ context.Context, current, candidate string) (imageComparison, error) {
		assert.Equal(t, r.daemon.tags["app:latest"], "sha256:old")
		assert.Equal(t, r.daemon.tags["app@"+newDigest], "sha256:new", "the candidate is gone before it is compared")
		return answer(current, candidate)
	}

	return r
}

func parted(fixed, remaining []string) func(string, string) (imageComparison, error) {
	return func(string, string) (imageComparison, error) {
		return imageComparison{Verdict: verdictNotWorse, FixedIDs: &fixed, RemainingIDs: &remaining}, nil
	}
}

func TestUpdateCheckSaysWhatIsFixedAndTouchesNothing(t *testing.T) {
	r := checkRig(t, parted([]string{"CVE-1"}, []string{"CVE-2"}))

	check := r.app.lookAtUpdate(context.Background(), []byte(gatedNext), nil)
	assert.Equal(t, check.view.State, updateCheckDone)
	assert.DeepEqual(t, check.view.Images, []codegen.UpdateCheckImage{{
		Service: "app", Image: "app:latest", CurrentId: "sha256:old", CandidateId: "sha256:new", Verdict: verdictNotWorse,
		FixedIds: []string{"CVE-1"}, RemainingIds: []string{"CVE-2"}, Added: []codegen.BlockedFinding{},
	}})
	assert.DeepEqual(t, check.view.UnchangedIds, []string{})
	// the image is kept for the update that likely follows
	assert.DeepEqual(t, check.pulled, []string{"app@" + newDigest})
	assert.Equal(t, len(r.daemon.calls), 0)

	assert.Equal(t, len(r.compose.calls), 0)
	onDisk, err := os.ReadFile(r.composeFile)
	assert.NilError(t, err)
	assert.Equal(t, string(onDisk), gatedCompose)
	left, err := filepath.Glob(filepath.Join(filepath.Dir(r.composeFile), ".update-check-*"))
	assert.NilError(t, err)
	assert.Equal(t, len(left), 0)
}

// Looked for on the other engine, the app's images would not be found, or be another app's.
func TestUpdateCheckUsesTheEngineOfTheApp(t *testing.T) {
	r := checkRig(t, parted([]string{"CVE-1"}, nil))
	was, daemon, pull := PodmanAppsPath, applyDocker, pullForCheck
	PodmanAppsPath = filepath.Join(t.TempDir(), "podman-apps.json")
	t.Cleanup(func() { PodmanAppsPath, applyDocker = was, daemon })
	assert.NilError(t, PodmanApps.Set("web", true))
	asked := []engine.Engine{}
	applyDocker = func(on engine.Engine) (api.Compose, client.APIClient, error) {
		asked = append(asked, on)
		return daemon(on)
	}
	pullForCheck = func(ctx context.Context, on engine.Engine, ref string) error {
		asked = append(asked, on)
		return pull(ctx, on, ref)
	}

	assert.Equal(t, r.app.lookAtUpdate(context.Background(), []byte(gatedNext), nil).view.State, updateCheckDone)
	assert.DeepEqual(t, asked, []engine.Engine{engine.Podman, engine.Podman})
}

func TestUpdateCheckRemovesAnImageThatFixesNothing(t *testing.T) {
	r := checkRig(t, parted([]string{}, []string{"CVE-1"}))

	r.daemon.tags["app@"+otherDigest] = "sha256:earlier"
	check := r.app.lookAtUpdate(context.Background(), []byte(gatedNext), []string{"app@" + otherDigest})
	assert.Equal(t, check.view.State, updateCheckDone)
	assert.Equal(t, len(check.pulled), 0)
	// what an earlier check left goes too
	assert.DeepEqual(t, r.daemon.calls, []string{"remove app@" + otherDigest, "remove app@" + newDigest})
}

// Checked again, the image kept the first time is compared, not removed, and still ours.
func TestUpdateCheckAgainKeepsTheSameImage(t *testing.T) {
	r := checkRig(t, parted([]string{"CVE-1"}, nil))
	for _, next := range []string{gatedNext, strings.Replace(gatedNext, "app:latest", "app:2", 1)} {
		first := r.app.lookAtUpdate(context.Background(), []byte(next), nil)
		again := r.app.lookAtUpdate(context.Background(), []byte(next), first.pulled)
		assert.Equal(t, again.view.State, updateCheckDone)
		assert.DeepEqual(t, again.view.Images, first.view.Images)
		assert.DeepEqual(t, again.pulled, first.pulled)
		assert.Equal(t, len(r.daemon.calls), 0)
		delete(r.daemon.tags, "app@"+newDigest)
	}

	// the registry is down: what is kept stays kept
	registryDigestOf = func(string) (string, error) { return "", errors.New("no route to host") }
	down := r.app.lookAtUpdate(context.Background(), []byte(gatedNext), []string{"app@" + newDigest})
	assert.Equal(t, down.view.State, updateCheckFailed)
	assert.DeepEqual(t, down.pulled, []string{"app@" + newDigest})
}

// An image that has a tag is somebody's: the box had it, or an update took it since.
func TestUpdateCheckNeverRemovesWhatItDidNotBring(t *testing.T) {
	for name, setup := range map[string]func(*gateRig){
		"it was here already":     func(r *gateRig) { r.daemon.tags["app@"+newDigest] = "sha256:new" },
		"another tag holds it":    func(r *gateRig) { r.daemon.tags["app:2.1"] = "sha256:new" },
		"something holds the app": func(*gateRig) { end, err := Begin("web", "update"); assert.NilError(t, err); t.Cleanup(end) },
	} {
		t.Run(name, func(t *testing.T) {
			r := checkRig(t, parted([]string{}, []string{"CVE-1"}))
			setup(r)
			check := r.app.lookAtUpdate(context.Background(), []byte(gatedNext), nil)
			assert.Equal(t, check.view.State, updateCheckDone)
			assert.Equal(t, len(r.daemon.calls), 0)
		})
	}
}

// An image made on this box is in no registry: the update leaves it as it is.
func TestUpdateCheckOfAnImageNoRegistryHas(t *testing.T) {
	r := checkRig(t, parted(nil, nil))
	registryDigestOf = func(string) (string, error) { return "", docker.ErrNotPublished }
	check := r.app.lookAtUpdate(context.Background(), []byte(gatedNext), nil)
	assert.Equal(t, check.view.State, updateCheckDone)
	assert.DeepEqual(t, check.view.UnchangedIds, []string{"sha256:old"})
}

// Not knowing is never "it fixes nothing": no list is filled, and the verdict says unknown.
func TestUpdateCheckNeverGuesses(t *testing.T) {
	for name, answer := range map[string]func(string, string) (imageComparison, error){
		"a module that cannot tell": func(string, string) (imageComparison, error) {
			return imageComparison{Verdict: verdictUnknown}, errors.New("not enough room")
		},
		"a module without the lists": func(string, string) (imageComparison, error) {
			return imageComparison{Verdict: verdictNotWorse, CurrentCritical: 6}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := checkRig(t, answer)
			check := r.app.lookAtUpdate(context.Background(), []byte(gatedNext), nil)
			assert.Equal(t, len(check.view.Images), 1)
			image := check.view.Images[0]
			assert.Equal(t, image.Verdict, verdictUnknown)
			assert.Assert(t, image.Reason != nil && *image.Reason != "")
			assert.Equal(t, len(image.FixedIds)+len(image.RemainingIds)+len(check.view.UnchangedIds), 0)
		})
	}
}

func TestUpdateCheckFailsWhenTheImageCannotBeDownloaded(t *testing.T) {
	r := checkRig(t, parted(nil, nil))
	pullForCheck = func(context.Context, engine.Engine, string) error { return errors.New("no space left on device") }

	check := r.app.lookAtUpdate(context.Background(), []byte(gatedNext), nil)
	assert.Equal(t, check.view.State, updateCheckFailed)
	assert.Assert(t, strings.Contains(*check.view.Message, "no space left on device"))
	assert.Equal(t, r.daemon.tags["app:latest"], "sha256:old")
}

// A check that fails before it looks at anything keeps what an earlier one left to remove.
func TestUpdateCheckFailingEarlyKeepsWhatWasLeft(t *testing.T) {
	r := checkRig(t, parted(nil, nil))

	check := r.app.lookAtUpdate(context.Background(), []byte("services: ["), []string{"app@" + otherDigest})
	assert.Equal(t, check.view.State, updateCheckFailed)
	assert.DeepEqual(t, check.pulled, []string{"app@" + otherDigest})
}

// One service moves, the other does not, and one the update drops is spoken of nowhere.
func TestUpdateCheckTellsUnchangedFromDropped(t *testing.T) {
	r := checkRig(t, parted([]string{"CVE-1"}, nil))
	r.daemon.tags["redis:7"] = "sha256:redis"
	registryDigestOf = func(ref string) (string, error) {
		if ref == "redis:7" {
			return otherDigest, nil
		}
		return newDigest, nil
	}
	r.daemon.tags["redis@"+otherDigest] = "sha256:redis"
	r.daemon.containers = append(r.daemon.containers, aContainer("web", "cache", "sha256:redis"), aContainer("web", "gone", "sha256:gone"))
	check := r.app.lookAtUpdate(context.Background(), []byte(gatedNext+"  cache:\n    image: redis:7\n"), nil)
	assert.Equal(t, len(check.view.Images), 1)
	assert.DeepEqual(t, check.view.UnchangedIds, []string{"sha256:redis"})
}

// The tag of another version had no image here, and has none after.
func TestUpdateCheckOfANewTag(t *testing.T) {
	r := checkRig(t, parted([]string{}, []string{"CVE-1"}))
	check := r.app.lookAtUpdate(context.Background(), []byte(strings.Replace(gatedNext, "app:latest", "app:2", 1)), nil)
	assert.Equal(t, check.view.Images[0].CandidateId, "sha256:new")
	assert.DeepEqual(t, r.daemon.calls, []string{"remove app@" + newDigest})
	_, tagged := r.daemon.tags["app:2"]
	assert.Assert(t, !tagged)
}

func TestUpdateCheckIsRefusedWithoutTheModuleOrOnABusyApp(t *testing.T) {
	r := checkRig(t, parted(nil, nil))
	assert.ErrorIs(t, r.app.StartUpdateCheck(), ErrNoScanModule)

	assert.NilError(t, os.WriteFile(filepath.Join(config.CommonInfo.RuntimePath, vulnScanURLFile), []byte("http://127.0.0.1:1"), 0o600))
	end, err := Begin("web", "update")
	assert.NilError(t, err)
	defer end()
	assert.Assert(t, errors.As(r.app.StartUpdateCheck(), new(ErrAppBusy)))
	assert.Equal(t, UpdateCheckOf("web").State, updateCheckNone)
}

func TestUpdateCheckRunsInTheBackgroundAndIsForgottenInTime(t *testing.T) {
	r := checkRig(t, parted([]string{"CVE-1"}, nil))
	withUpdateService(t)
	assert.NilError(t, os.WriteFile(filepath.Join(config.CommonInfo.RuntimePath, vulnScanURLFile), []byte("http://127.0.0.1:1"), 0o600))
	assert.NilError(t, r.app.StartUpdateCheck())
	for i := 0; UpdateCheckOf("web").State == updateCheckRunning && i < 500; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	assert.Equal(t, UpdateCheckOf("web").State, updateCheckDone)

	// the app is free while its images are compared, and only one check runs at a time
	release := make(chan struct{})
	compareWithModule = func(context.Context, string, string) (imageComparison, error) {
		<-release
		return imageComparison{}, nil
	}
	waitMarkGone := func() {
		for i := 0; appOperationRunning("web", "update-check-scan") && i < 500; i++ {
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitMarkGone()
	assert.NilError(t, r.app.StartUpdateCheck())
	assert.Assert(t, errors.As(r.app.StartUpdateCheck(), new(ErrAppBusy)))
	end, err := Begin("web", "update")
	assert.NilError(t, err)
	end()
	// the app is updated meanwhile: what the check finds is about images it no longer runs
	forgetUpdateCheck("web")
	close(release)
	waitMarkGone()
	assert.Equal(t, UpdateCheckOf("web").State, updateCheckNone)

	compareWithModule = func(context.Context, string, string) (imageComparison, error) { return imageComparison{}, nil }
	assert.NilError(t, r.app.StartUpdateCheck())
	waitMarkGone()
	updateChecks.Lock()
	check := updateChecks.byApp["web"]
	old := time.Now().Add(-updateCheckKept - time.Minute)
	check.view.FinishedAt = &old
	updateChecks.byApp["web"] = check
	updateChecks.Unlock()
	assert.Equal(t, UpdateCheckOf("web").State, updateCheckNone)
}

func TestPullErrorIsReadFromTheAnswer(t *testing.T) {
	assert.NilError(t, pullError(strings.NewReader("{\"status\":\"Pulling\"}\n{\"status\":\"Done\"}\n")))
	err := pullError(strings.NewReader("{\"status\":\"Pulling\"}\n{\"errorDetail\":{\"message\":\"no space left\"},\"error\":\"no space left\"}\n"))
	assert.ErrorContains(t, err, "no space left")
}
