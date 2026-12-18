package service

import (
	"context"
	stdjson "encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"gotest.tools/v3/assert"
)

// useUpdateChecksFile points the checks at a file of the test's own, read again from scratch.
func useUpdateChecksFile(t *testing.T) string {
	t.Helper()
	was := UpdateChecksPath
	UpdateChecksPath = filepath.Join(t.TempDir(), "update-checks.json")
	reset := func() {
		updateChecks.Lock()
		updateChecks.loaded, updateChecks.byApp = false, map[string]updateCheck{}
		updateChecks.Unlock()
	}
	reset()
	t.Cleanup(func() {
		UpdateChecksPath = was
		reset()
	})

	return UpdateChecksPath
}

// fakeModule answers the module's routes on this box with what answers holds, by path.
func fakeModule(t *testing.T, answers map[string]any) *[]string {
	t.Helper()
	asked := &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*asked = append(*asked, r.URL.Path)
		answer, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = stdjson.NewEncoder(w).Encode(map[string]any{"data": answer})
	}))
	t.Cleanup(server.Close)
	setRuntimePathForTest(t)
	assert.NilError(t, os.WriteFile(filepath.Join(config.CommonInfo.RuntimePath, vulnScanURLFile), []byte(server.URL), 0o600))

	return asked
}

func doneCheck(finished time.Time, refs ...string) updateCheck {
	return updateCheck{refs: refs, view: codegen.UpdateCheck{
		State: updateCheckDone, StartedAt: &finished, FinishedAt: &finished, UnchangedIds: []string{},
		Images: []codegen.UpdateCheckImage{{Service: "app", CurrentId: "sha256:old", CandidateId: "sha256:new", Verdict: verdictNotWorse, FixedIds: []string{}, RemainingIds: []string{"CVE-1"}}},
	}}
}

func TestUpdateChecksOutliveARestart(t *testing.T) {
	path := useUpdateChecksFile(t)
	finished := time.Now().Add(-time.Hour).Truncate(time.Second)
	started := time.Now()

	lockUpdateChecks()
	updateChecks.byApp["web"] = doneCheck(finished, "app@"+newDigest)
	updateChecks.byApp["db"] = updateCheck{pulled: []string{"db@" + otherDigest}, view: codegen.UpdateCheck{State: updateCheckRunning, StartedAt: &started}}
	saveUpdateChecks()
	updateChecks.Unlock()

	// the service starts again
	updateChecks.loaded, updateChecks.byApp = false, map[string]updateCheck{}
	web := UpdateCheckOf("web")
	assert.Equal(t, web.State, updateCheckDone)
	assert.DeepEqual(t, web.Images[0].RemainingIds, []string{"CVE-1"})
	assert.DeepEqual(t, updateChecks.byApp["web"].refs, []string{"app@" + newDigest})
	// a check cut short never ends: it is said so, and what it had left is still known
	db := UpdateCheckOf("db")
	assert.Equal(t, db.State, updateCheckFailed)
	assert.DeepEqual(t, updateChecks.byApp["db"].pulled, []string{"db@" + otherDigest})

	forgetUpdateCheck("web")
	content, err := os.ReadFile(path)
	assert.NilError(t, err)
	saved := map[string]savedCheck{}
	assert.NilError(t, stdjson.Unmarshal(content, &saved))
	_, still := saved["web"]
	assert.Assert(t, !still, "a forgotten check is gone from the file")
}

func TestAnUpdateCheckGrowsOldUnlessANightConfirmsIt(t *testing.T) {
	old := time.Now().Add(-8 * 24 * time.Hour)
	check := doneCheck(old)
	assert.Assert(t, check.expired())
	recent := time.Now().Add(-time.Hour)
	check.confirmedAt = &recent
	assert.Assert(t, !check.expired())
}

func TestTheNightSkipsImagesItAlreadyLookedAt(t *testing.T) {
	path := useUpdateChecksFile(t)
	finding := func(id, severity string, exploited bool) map[string]any {
		return map[string]any{"id": id, "severity": severity, "exploited": exploited}
	}
	detail := func(findings ...map[string]any) map[string]any {
		return map[string]any{"app": "web", "images": []any{map[string]any{"image_id": "sha256:old", "findings": findings}}}
	}
	app := &ComposeApp{Name: "web"}
	refs := []string{"app@" + newDigest}
	set := func() {
		lockUpdateChecks()
		updateChecks.byApp["web"] = doneCheck(time.Now().Add(-time.Hour), refs...)
		updateChecks.Unlock()
	}

	// the same images, and nothing the check did not compare: it holds, and the night says so
	set()
	fakeModule(t, map[string]any{"/v2/vuln_scan/apps/web": detail(finding("CVE-1", "CRITICAL", false), finding("CVE-9", "HIGH", false))})
	assert.Assert(t, app.updateCheckHolds(context.Background(), refs))
	assert.Assert(t, updateChecks.byApp["web"].confirmedAt != nil)
	content, err := os.ReadFile(path)
	assert.NilError(t, err)
	assert.Assert(t, stdjson.Valid(content) && len(content) > 2, "the confirmation is written")

	// the registry publishes another image: looked at again, without asking the module
	set()
	asked := fakeModule(t, map[string]any{})
	assert.Assert(t, !app.updateCheckHolds(context.Background(), []string{"app@" + otherDigest}))
	assert.Equal(t, len(*asked), 0)

	// tonight's scan found a critical one, or an exploited one, the check never compared
	for _, found := range []map[string]any{finding("CVE-2", "CRITICAL", false), finding("CVE-3", "HIGH", true)} {
		set()
		fakeModule(t, map[string]any{"/v2/vuln_scan/apps/web": detail(finding("CVE-1", "CRITICAL", false), found)})
		assert.Assert(t, !app.updateCheckHolds(context.Background(), refs), "%v", found)
	}

	// the module does not answer: looked at again rather than trusted
	set()
	fakeModule(t, map[string]any{})
	assert.Assert(t, !app.updateCheckHolds(context.Background(), refs))
}

func TestTheNightWaitsForTheScanOfTheNight(t *testing.T) {
	useUpdateChecksFile(t)
	t.Cleanup(func() { updateCheckNight.last = time.Time{} })
	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.Local)
	slot := time.Date(2026, 12, 18, 5, 30, 0, 0, time.Local)

	for _, status := range []map[string]any{
		{"running": true, "last_run": slot.Add(time.Minute)},
		{"running": false, "last_run": slot.Add(-24 * time.Hour)},
	} {
		asked := fakeModule(t, map[string]any{"/v2/vuln_scan/status": status})
		RunDueUpdateChecks(context.Background(), now)
		assert.DeepEqual(t, *asked, []string{"/v2/vuln_scan/status"})
		assert.Assert(t, updateCheckNight.last.IsZero())
	}

	// past the window, nothing is asked at all
	asked := fakeModule(t, map[string]any{})
	RunDueUpdateChecks(context.Background(), slot.Add(updateCheckWindow+time.Minute))
	assert.Equal(t, len(*asked), 0)
}

func TestUpdateCheckRemembersTheImagesItLookedAt(t *testing.T) {
	useUpdateChecksFile(t)
	r := checkRig(t, parted(nil, []string{"CVE-1"}))

	check := r.app.lookAtUpdate(context.Background(), []byte(gatedNext), nil)
	assert.Equal(t, check.view.State, updateCheckDone)
	assert.DeepEqual(t, check.refs, []string{"app@" + newDigest})
}
