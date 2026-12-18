package service

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"sync"
	"time"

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

// updateCheckNight is held while a night runs; last is the slot of the night that ran.
var updateCheckNight struct {
	sync.Mutex
	last time.Time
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
	if err := callModule(ctx, http.MethodGet, "/v2/vuln_scan/status", nil, &status); err != nil || status.Running || status.LastRun == nil || status.LastRun.Before(slot) {
		return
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
		if !summary.Actionable || summary.Loose || !ok || UpdateChecksOff.Has(summary.App) {
			continue
		}
		busy, err := app.checkAtNight(ctx)
		again = again || busy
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
	if a.updateCheckHolds(ctx, refs) {
		return false, nil
	}
	if room, err := dockerRoom(ctx); err != nil || room < updateCheckMinRoom {
		return false, errors.Join(ErrNoRoomForCheck, err)
	}

	if err := a.StartUpdateCheck(); err != nil {
		return errors.As(err, &ErrAppBusy{}), err
	}
	for UpdateCheckOf(a.Name).State == updateCheckRunning {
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
	_, cli, err := applyDocker()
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

// updateCheckHolds says the app's last check still answers: it looked at these very images, and
// every critical or exploited vulnerability the module now finds in the app's images is one it
// compared. A night that finds so says it, which keeps the answer from growing old.
func (a *ComposeApp) updateCheckHolds(ctx context.Context, refs []string) bool {
	lockUpdateChecks()
	check, ok := updateChecks.byApp[a.Name]
	updateChecks.Unlock()
	if !ok || check.view.State != updateCheckDone || check.expired() || !slices.Equal(check.refs, refs) {
		return false
	}

	var detail struct {
		Images []struct {
			ImageID  string `json:"image_id"`
			Findings []struct {
				ID        string `json:"id"`
				Severity  string `json:"severity"`
				Exploited bool   `json:"exploited"`
			} `json:"findings"`
		} `json:"images"`
	}
	if err := callModule(ctx, http.MethodGet, "/v2/vuln_scan/apps/"+url.PathEscape(a.Name), nil, &detail); err != nil {
		return false
	}
	compared := map[string]bool{}
	for _, image := range check.view.Images {
		// an image the module could not compare stays so until the update moves
		if image.Reason != nil {
			compared[image.CurrentId] = true
		}
		for _, id := range slices.Concat(image.FixedIds, image.RemainingIds) {
			compared[image.CurrentId+" "+id] = true
		}
	}
	for _, image := range detail.Images {
		if compared[image.ImageID] || slices.Contains(check.view.UnchangedIds, image.ImageID) {
			continue
		}
		for _, finding := range image.Findings {
			if (finding.Severity == "CRITICAL" || finding.Exploited) && !compared[image.ImageID+" "+finding.ID] {
				return false
			}
		}
	}

	now := time.Now()
	lockUpdateChecks()
	defer updateChecks.Unlock()
	if current, ok := updateChecks.byApp[a.Name]; ok && current.view.FinishedAt == check.view.FinishedAt {
		current.confirmedAt = &now
		updateChecks.byApp[a.Name] = current
		saveUpdateChecks()
	}

	return true
}

// dockerRoom is the room left where Docker keeps its images. A variable so a test says how much.
var dockerRoom = func(ctx context.Context) (int64, error) {
	volumes, err := dockerVolumesRoot(ctx)
	if err != nil {
		return 0, err
	}

	return freeBytes(filepath.Dir(volumes))
}
