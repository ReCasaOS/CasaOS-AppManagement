package service

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// Every night, once the scan module has scanned the apps, the update of each app it flags (a
// critical vulnerability, or one attackers exploit, and an update offered) is looked at as the
// owner's button would. An update whose images were already looked at is not downloaded again.

// updateCheckSlot is when the night may start: the module's own scan starts then (05:30), and
// the night waits for it to end.
var updateCheckSlot = BackupSchedule{Every: ScheduleDaily, At: "05:30"}

const (
	// updateCheckWindow is how long after its slot a night may still start
	updateCheckWindow = 6 * time.Hour
	// updateCheckMinRoom is the room Docker must have left before a night downloads anything
	updateCheckMinRoom int64 = 20 << 30
	// updateCheckPoll is how often the night looks whether the check of an app ended
	updateCheckPoll = 15 * time.Second
)

// ErrNoRoomForCheck: Docker has too little room left for the night to download an update.
var ErrNoRoomForCheck = errors.New("not enough room left for Docker to download the update")

// updateCheckNight is held while a night runs. last is the slot of the night that ended, and
// tried the apps tonight already looked at: a tick that finds one busy tries that one alone again.
var updateCheckNight struct {
	sync.Mutex
	last, slot time.Time
	tried      map[string]bool
}

// RunDueUpdateChecks runs tonight's checks when they are due. The job ticks every ten minutes:
// a night that found an app busy tries it again at the next tick.
func RunDueUpdateChecks(ctx context.Context, now time.Time) {
	slot, err := mostRecentSlot(updateCheckSlot, now)
	if err != nil || now.Sub(slot) > updateCheckWindow || !scanModulePresent() || !updateCheckNight.TryLock() {
		return
	}
	defer updateCheckNight.Unlock()
	if !updateCheckNight.last.Before(slot) {
		return
	}

	// tonight's scan first: it says which apps to look at
	var status struct {
		Running bool       `json:"running"`
		LastRun *time.Time `json:"last_run"`
	}
	// last_error is not looked at: one image that cannot be scanned sets it every night. What
	// the module could not scan is told image by image (see moduleFindings).
	if err := callModule(ctx, http.MethodGet, "/v2/vuln_scan/status", nil, &status); err != nil || status.Running || status.LastRun == nil || status.LastRun.Before(slot) {
		return
	}
	if !updateCheckNight.slot.Equal(slot) {
		updateCheckNight.slot, updateCheckNight.tried = slot, map[string]bool{}
	}
	var flagged []struct {
		App        string `json:"app"`
		Loose      bool   `json:"loose"`
		Actionable bool   `json:"actionable"`
	}
	if err := callModule(ctx, http.MethodGet, "/v2/vuln_scan/apps", nil, &flagged); err != nil {
		logger.Info("tonight's checks of the updates did not run", zap.Error(err))
		return
	}
	apps, err := MyService.Compose().List(ctx)
	if err != nil {
		logger.Info("tonight's checks of the updates did not run", zap.Error(err))
		return
	}

	again := false
	for _, summary := range flagged {
		app, ok := apps[summary.App]
		if !summary.Actionable || summary.Loose || !ok || UpdateChecksOff.Has(summary.App) || updateCheckNight.tried[summary.App] {
			continue
		}
		busy, err := app.checkAtNight(ctx)
		again = again || busy
		updateCheckNight.tried[summary.App] = !busy
		if err != nil {
			logger.Info("the update was not checked tonight", zap.String("name", summary.App), zap.Error(err))
		}
		if ctx.Err() != nil {
			return
		}
	}
	if !again {
		updateCheckNight.last = slot
	}
}

// checkAtNight looks at the app's update unless its last check still answers, and waits for the
// end: one app at a time, tonight's downloads do not pile up. busy is an app something holds.
func (a *ComposeApp) checkAtNight(ctx context.Context) (busy bool, err error) {
	if held(a.Name) {
		return true, nil
	}
	refs, err := a.updateRefs(ctx)
	if err != nil {
		return false, err
	}
	// a local tag can name another image under the same words: only digests are confirmed
	if !slices.ContainsFunc(refs, func(ref string) bool { return !strings.Contains(ref, "@") }) && a.updateCheckHolds(ctx, refs) {
		return false, nil
	}
	if room, err := dockerRoom(ctx); err != nil || room < updateCheckMinRoom {
		return false, errors.Join(ErrNoRoomForCheck, err)
	}

	if err := a.StartUpdateCheck(); err != nil {
		return errors.As(err, &ErrAppBusy{}), err
	}
	// the worker, not its answer: an uninstall drops the answer while the worker still runs
	for appOperationRunning(a.Name, updateCheckKind+"-scan") {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(updateCheckPoll):
		}
	}

	return false, nil
}

// updateRefs is every image the update would run, `name@digest` as the registries publish them
// now, sorted: asked without downloading anything.
func (a *ComposeApp) updateRefs(ctx context.Context) ([]string, error) {
	newComposeYAML, ctx, err := a.prepareUpdate(common.WithProperties(ctx, map[string]string{}))
	if err != nil {
		return nil, err
	}
	next, err := a.loadBeside(newComposeYAML)
	if err != nil {
		return nil, err
	}
	_, cli, err := applyDocker(a.engine())
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	refs := []string{}
	for _, name := range pulledServiceNames(next.Services) {
		if image := next.Services[name].Image; image != "" {
			ref, _, err := pinnedRef(ctx, cli, image)
			if err != nil {
				return nil, err
			}
			refs = append(refs, ref)
		}
	}

	return slices.Compact(slices.Sorted(slices.Values(refs))), nil
}

// updateCheckHolds says the app's last check still answers: it looked at these very images not
// long ago, the module could compare each of them, and every critical or exploited vulnerability
// it finds now in the app's images is one it found when the check ended. A night that finds so
// says it: the registry still publishes what was looked at.
func (a *ComposeApp) updateCheckHolds(ctx context.Context, refs []string) bool {
	lockUpdateChecks()
	check, ok := updateChecks.byApp[a.Name]
	updateChecks.Unlock()
	if !ok || check.view.State != updateCheckDone || check.expired() || !slices.Equal(check.refs, refs) ||
		check.view.FinishedAt == nil || time.Since(*check.view.FinishedAt) > updateCheckRedo {
		return false
	}
	// What the module could not compare, or could not scan, when the check ended may be passing
	// or for good: such an answer is let grow old (updateCheckFresh) rather than confirmed, and
	// looked at again then, not every night.
	if check.seen == nil || slices.ContainsFunc(check.view.Images, func(image codegen.UpdateCheckImage) bool { return image.Reason != nil }) {
		return true
	}
	now, err := moduleFindings(ctx, a.Name)
	if err != nil || len(now) == 0 {
		return false
	}
	for _, found := range now {
		if !slices.Contains(check.seen, found) {
			return false
		}
	}

	confirmed := time.Now()
	lockUpdateChecks()
	defer updateChecks.Unlock()
	if current, ok := updateChecks.byApp[a.Name]; ok && current.view.FinishedAt == check.view.FinishedAt {
		current.confirmedAt = &confirmed
		updateChecks.byApp[a.Name] = current
		saveUpdateChecks()
	}

	return true
}

// errNotScanned: the module skipped one of the app's images, or lists none of them.
var errNotScanned = errors.New("the scan module has not scanned every image of the app")

// moduleFindings is every critical or exploited vulnerability the module finds now in the app's
// images, "imageID vulnID", sorted. An image it skipped is an error: nothing is known of it.
func moduleFindings(ctx context.Context, app string) ([]string, error) {
	var detail struct {
		Images []struct {
			ImageID  string `json:"image_id"`
			Skipped  string `json:"skipped"`
			Findings []struct {
				ID        string `json:"id"`
				Severity  string `json:"severity"`
				Exploited bool   `json:"exploited"`
			} `json:"findings"`
		} `json:"images"`
	}
	if err := callModule(ctx, http.MethodGet, "/v2/vuln_scan/apps/"+url.PathEscape(app), nil, &detail); err != nil {
		return nil, err
	}
	if len(detail.Images) == 0 {
		return nil, errNotScanned
	}
	found := []string{}
	for _, image := range detail.Images {
		if image.Skipped != "" {
			return nil, errNotScanned
		}
		for _, finding := range image.Findings {
			if finding.Severity == "CRITICAL" || finding.Exploited {
				found = append(found, image.ImageID+" "+finding.ID)
			}
		}
	}

	return slices.Compact(slices.Sorted(slices.Values(found))), nil
}

// seenFindings is moduleFindings when a check ends, nil when the module cannot say: the night
// then looks at the update again rather than trust the answer.
func seenFindings(ctx context.Context, app string) []string {
	// its own time: the compares may have used up the check's
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	found, err := moduleFindings(ctx, app)
	if err != nil {
		return nil
	}

	return found
}

// dockerRoom is the room left where Docker keeps its images. A variable so a test says how much.
var dockerRoom = func(ctx context.Context) (int64, error) {
	volumes, err := dockerVolumesRoot(ctx)
	if err != nil {
		return 0, err
	}

	return freeBytes(filepath.Dir(volumes))
}
