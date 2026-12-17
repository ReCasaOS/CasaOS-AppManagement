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
	"gotest.tools/v3/assert"
)

// checkRig is the app of the gate's tests before any pull: its tag and its container are on
// sha256:old, and a pull moves the tag to sha256:new.
func checkRig(t *testing.T, answer func(current, candidate string) (imageComparison, error)) *gateRig {
	t.Helper()
	r := newGateRig(t, nil)
	r.daemon.tags["app:latest"] = "sha256:old"
	wasPull, wasCompare := pullForCheck, compareWithModule
	t.Cleanup(func() {
		pullForCheck, compareWithModule = wasPull, wasCompare
		forgetUpdateCheck("web")
	})
	pullForCheck = func(_ context.Context, ref string) error {
		r.daemon.tags[ref] = "sha256:new"
		return nil
	}
	compareWithModule = func(_ context.Context, current, candidate string) (imageComparison, error) {
		// the scans take minutes: no tag may point at the candidate meanwhile
		assert.Equal(t, r.daemon.tags["app:latest"], "sha256:old")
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
	assert.DeepEqual(t, check.pulled, []string{"sha256:new"})
	assert.Equal(t, len(r.daemon.removed), 0)

	assert.Equal(t, len(r.compose.calls), 0)
	onDisk, err := os.ReadFile(r.composeFile)
	assert.NilError(t, err)
	assert.Equal(t, string(onDisk), gatedCompose)
	left, err := filepath.Glob(filepath.Join(filepath.Dir(r.composeFile), ".update-check-*"))
	assert.NilError(t, err)
	assert.Equal(t, len(left), 0)
}

func TestUpdateCheckRemovesAnImageThatFixesNothing(t *testing.T) {
	r := checkRig(t, parted([]string{}, []string{"CVE-1"}))

	check := r.app.lookAtUpdate(context.Background(), []byte(gatedNext), []string{"sha256:earlier"})
	assert.Equal(t, check.view.State, updateCheckDone)
	assert.Equal(t, len(check.pulled), 0)
	// what an earlier check left goes too, and nothing before the tag is back
	assert.DeepEqual(t, r.daemon.calls, []string{"tag app:latest sha256:old", "remove sha256:earlier", "remove sha256:new"})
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
	pullForCheck = func(context.Context, string) error { return errors.New("no space left on device") }

	check := r.app.lookAtUpdate(context.Background(), []byte(gatedNext), nil)
	assert.Equal(t, check.view.State, updateCheckFailed)
	assert.Assert(t, strings.Contains(*check.view.Message, "no space left on device"))
	assert.Equal(t, r.daemon.tags["app:latest"], "sha256:old")
}

// One service moves, the other does not, and one the update drops is spoken of nowhere.
func TestUpdateCheckTellsUnchangedFromDropped(t *testing.T) {
	r := checkRig(t, parted([]string{"CVE-1"}, nil))
	r.daemon.tags["redis:7"] = "sha256:redis"
	r.daemon.containers = append(r.daemon.containers, aContainer("web", "cache", "sha256:redis"), aContainer("web", "gone", "sha256:gone"))
	pullForCheck = func(_ context.Context, ref string) error {
		if ref == "app:latest" {
			r.daemon.tags[ref] = "sha256:new"
		}
		return nil
	}

	check := r.app.lookAtUpdate(context.Background(), []byte(gatedNext+"  cache:\n    image: redis:7\n"), nil)
	assert.Equal(t, len(check.view.Images), 1)
	assert.DeepEqual(t, check.view.UnchangedIds, []string{"sha256:redis"})
}

// The tag of another version had no image here: there is nothing to point it back at.
func TestUpdateCheckOfANewTag(t *testing.T) {
	r := checkRig(t, parted([]string{}, []string{"CVE-1"}))
	check := r.app.lookAtUpdate(context.Background(), []byte(strings.Replace(gatedNext, "app:latest", "app:2", 1)), nil)
	assert.Equal(t, check.view.Images[0].CandidateId, "sha256:new")
	assert.DeepEqual(t, r.daemon.calls, []string{"remove sha256:new"})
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
