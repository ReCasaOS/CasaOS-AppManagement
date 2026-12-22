package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	units "github.com/docker/go-units"
	"go.uber.org/zap"
)

// Every app at once.
//
// The grid updates one app at a time: a click, a card, a toast. A box with fifteen
// apps that all moved is fifteen clicks, and fifteen chances to miss one. This runs
// the same update for a list of apps in one go, one after another -- pulls are
// heavy and two at once help nobody -- and on the box itself rather than from a
// browser tab, so a laptop lid closed halfway does not leave half the apps updated
// and no record of which. What the run is doing is kept here, so the dashboard can
// show it, or come back to it.
//
// First the plan: what updating everything would do, app by app, image by image,
// so that a person confirms a list and not a word. Then the run.

// ErrUpdateAllRunning is answered to a second run asked for while one is going.
var ErrUpdateAllRunning = errors.New("an update of every app is already running")

// PlanUpdateAll says what updating every app at once would do, from what is already
// known: the catalogue, and the last image check. It asks no registry; the caller
// does first, if it wants the answer fresh. `available` is the update button's own
// answer for an app, `storeCompose` the catalogue's compose file for a store app.
//
// measureCopy measures each app's copy before the update, a walk of its data that ctx stops:
// without it, every app says it has room.
func PlanUpdateAll(ctx context.Context, apps map[string]*ComposeApp, available func(*ComposeApp) bool, storeCompose func(string) (*ComposeApp, error), measureCopy bool) []codegen.ComposeAppUpdatePlanApp {
	plan := []codegen.ComposeAppUpdatePlanApp{}

	names := make([]string, 0, len(apps))
	for name := range apps {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		app := apps[name]
		if !available(app) {
			continue
		}

		entry := codegen.ComposeAppUpdatePlanApp{
			Id:       name,
			Title:    name,
			Kind:     codegen.Image,
			Services: []codegen.ComposeAppUpdatePlanService{},
			CopyRoom: true,
		}
		if measureCopy {
			room := planCopyRoom(ctx, app)
			entry.CopyRoom, entry.CopyBytes, entry.Room = room.Fits, room.Bytes, &room
		}

		var store *ComposeApp
		if info, err := app.StoreInfo(false); err == nil && info != nil {
			if title := info.Title["en_us"]; title != "" {
				entry.Title = title
			}
			entry.Icon = info.Icon
		}
		if id, err := app.CatalogueAppID(); err == nil && id != "" {
			if s, err := storeCompose(id); err == nil {
				store = s
			}
		}

		// The catalogue moves an image: that is the update, service by service. When
		// it moves none, the update is a re-pull of the tags the app already names,
		// because the last image check found a newer build under one of them: the
		// services it named, or, when it named none (an answer kept by an older
		// version), every service a pull fetches. A service built on this box is never
		// pulled, so it is never listed as getting a newer build. Names kept that the
		// app no longer has (a service renamed since the check) are no answer either.
		moved := []string{}
		for _, service := range MovedServices(name) {
			if _, ok := app.Services[service]; ok {
				moved = append(moved, service)
			}
		}
		changed := []codegen.ComposeAppUpdatePlanService{}
		all := []codegen.ComposeAppUpdatePlanService{}
		for _, service := range sortedServiceNames(app.Services) {
			image := app.Services[service].Image
			if app.Services[service].Build == nil && (len(moved) == 0 || slices.Contains(moved, service)) {
				all = append(all, codegen.ComposeAppUpdatePlanService{Name: service, From: image, To: image})
			}
			if store == nil {
				continue
			}
			storeService, ok := store.Services[service]
			if !ok || storeService.Image == image || !updateWritesStoreImage(image, storeService.Image) {
				continue
			}
			changed = append(changed, codegen.ComposeAppUpdatePlanService{Name: service, From: image, To: storeService.Image})
		}
		if len(changed) > 0 {
			entry.Kind = codegen.Catalogue
			entry.Services = changed
		} else {
			entry.Services = all
		}

		plan = append(plan, entry)
	}

	return plan
}

// planCopyRoom is whether the copy before the app's update fits, its size and its disk's room. A variable
// so a test measures no disk.
var planCopyRoom = beforeUpdateRoomFor

// The run in progress, or the last one. One at a time: a second list while the
// first is going would only queue behind it, and two lists is what a person clicked
// twice, not what they meant.
var updateAll struct {
	sync.Mutex
	run *codegen.ComposeAppUpdateRun
	// set while the nightly update of the apps runs (app_auto_update.go)
	night bool
}

// ForgetFinishedUpdateAllRun forgets the last run once it is over, as a restart of this
// service does; a run in progress is kept. It reports whether nothing is held any more.
func ForgetFinishedUpdateAllRun() bool {
	updateAll.Lock()
	defer updateAll.Unlock()

	if updateAll.run != nil && updateAll.run.FinishedAt == nil {
		return false
	}
	updateAll.run = nil

	return true
}

// CurrentUpdateAllRun is a copy of the run in progress or of the last one, or nil
// when none has run since this service started.
func CurrentUpdateAllRun() *codegen.ComposeAppUpdateRun {
	updateAll.Lock()
	defer updateAll.Unlock()

	return copyOfUpdateAllRun()
}

func copyOfUpdateAllRun() *codegen.ComposeAppUpdateRun {
	if updateAll.run == nil {
		return nil
	}

	run := *updateAll.run
	run.Apps = append([]codegen.ComposeAppUpdateRunApp(nil), updateAll.run.Apps...)

	return &run
}

// updateOneApp does one app of a run and says what became of it. withoutCopy is the owner's
// "update without a copy if there is no room".
type updateOneApp func(ctx context.Context, id string, withoutCopy bool) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage)

// StartUpdateAll runs the apps named, in that order, one after another, and returns
// the run as it starts. The apps in withoutCopy are updated without a copy of their data
// when there is no room for one.
func StartUpdateAll(ids, withoutCopy []string, update updateOneApp) (*codegen.ComposeAppUpdateRun, error) {
	updateAll.Lock()
	defer updateAll.Unlock()

	if updateAll.run != nil && updateAll.run.FinishedAt == nil {
		return nil, ErrUpdateAllRunning
	}
	if updateAll.night {
		return nil, fmt.Errorf("%w: the nightly update of the apps is running", ErrUpdateAllRunning)
	}

	run := &codegen.ComposeAppUpdateRun{StartedAt: time.Now(), Apps: make([]codegen.ComposeAppUpdateRunApp, 0, len(ids))}
	for _, id := range ids {
		run.Apps = append(run.Apps, codegen.ComposeAppUpdateRunApp{Id: id, State: codegen.ComposeAppUpdateRunAppStateQueued})
	}
	updateAll.run = run

	go runUpdateAll(run, withoutCopy, update)

	return copyOfUpdateAllRun(), nil
}

func runUpdateAll(run *codegen.ComposeAppUpdateRun, withoutCopy []string, update updateOneApp) {
	for i := range run.Apps {
		setUpdateAllState(run, i, codegen.ComposeAppUpdateRunAppStateUpdating, "", nil)
		id := run.Apps[i].Id
		state, message, blocked := update(context.Background(), id, slices.Contains(withoutCopy, id))
		setUpdateAllState(run, i, state, message, blocked)
	}

	updateAll.Lock()
	defer updateAll.Unlock()
	now := time.Now()
	run.FinishedAt = &now
}

func setUpdateAllState(run *codegen.ComposeAppUpdateRun, i int, state codegen.ComposeAppUpdateRunAppState, message string, blocked []BlockedImage) {
	updateAll.Lock()
	defer updateAll.Unlock()

	run.Apps[i].State = state
	if message == "" {
		run.Apps[i].Message = nil
	} else {
		run.Apps[i].Message = &message
	}
	run.Apps[i].Blocked = blockedView(blocked)
}

// blockedView is the images a block stopped on, as the API says them; nil when none.
func blockedView(blocked []BlockedImage) *[]codegen.BlockedImage {
	if len(blocked) == 0 {
		return nil
	}
	images := make([]codegen.BlockedImage, 0, len(blocked))
	for _, b := range blocked {
		image := codegen.BlockedImage{
			Service: b.Service, Image: b.Image, Id: b.ID,
			Current: b.Current, Candidate: b.Candidate, Added: b.Added,
		}
		if len(b.RepoDigests) > 0 {
			image.RepoDigests = &b.RepoDigests
		}
		images = append(images, image)
	}

	return &images
}

// UpdateOneForRun is what the run does to one app: what the update button does,
// the check its name promises included, waited for; and the reason, when nothing
// happens.
// UpdateAvailableForRun is the check UpdateOneForRun starts with, alone: whether the app
// has an update, from the registries asked again, and the reason when it has none or
// the check failed.
func UpdateAvailableForRun(ctx context.Context, id string) (bool, codegen.ComposeAppUpdateRunAppState, string) {
	apps, err := MyService.Compose().List(ctx)
	if err != nil {
		return false, codegen.ComposeAppUpdateRunAppStateFailed, err.Error()
	}

	app, ok := apps[id]
	if !ok {
		return false, codegen.ComposeAppUpdateRunAppStateFailed, "not installed"
	}

	if err := CheckImageUpdatesForApp(ctx, app); err != nil {
		logger.Info("could not check images", zap.Error(err), zap.String("appID", id))
	}
	MyService.AppStoreManagement().ForgetUpgradable(id)

	if available, reason := MyService.AppStoreManagement().UpdateAvailability(app); !available {
		return false, codegen.ComposeAppUpdateRunAppStateCurrent, reason
	}

	return true, "", ""
}

func UpdateOneForRun(ctx context.Context, id string, withoutCopy bool) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
	apps, err := MyService.Compose().List(ctx)
	if err != nil {
		return codegen.ComposeAppUpdateRunAppStateFailed, err.Error(), nil
	}

	app, ok := apps[id]
	if !ok {
		return codegen.ComposeAppUpdateRunAppStateFailed, "not installed", nil
	}

	if err := CheckImageUpdatesForApp(ctx, app); err != nil {
		logger.Info("could not check images before updating", zap.Error(err), zap.String("appID", id))
	}
	// the cached answer is an hour old at most, which outlives the check just made
	MyService.AppStoreManagement().ForgetUpgradable(id)

	if available, reason := MyService.AppStoreManagement().UpdateAvailability(app); !available {
		return codegen.ComposeAppUpdateRunAppStateCurrent, reason, nil
	}

	// the events of this update name the app, as the update button's do
	return updateOutcome(app.UpdateNow(common.WithProperties(ctx, map[string]string{}), withoutCopy))
}

// updateOutcome is what the run says of an update that took the copy copied (nil: none) and
// ended with err. A busy app, a blocked update and no room for the copy are not failures:
// the app runs what it ran before, and the run names the images it stopped on.
func updateOutcome(copied *BeforeUpdateManifest, err error) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
	// held by something else -- an automatic restart, a backup: not tried, so not a failure
	if errors.As(err, new(ErrAppBusy)) {
		return codegen.ComposeAppUpdateRunAppStateQueued, "busy: tried again at the next run", nil
	}
	var blocked *UpdateBlockedError
	if errors.As(err, &blocked) {
		return codegen.ComposeAppUpdateRunAppStateBlocked, blocked.Error(), blocked.Images
	}
	if errors.Is(err, ErrNoRoomForCopy) {
		return codegen.ComposeAppUpdateRunAppStateNoCopyRoom, "left as it is: not enough room for the copy before the update", nil
	}
	if err != nil {
		return codegen.ComposeAppUpdateRunAppStateFailed, err.Error(), nil
	}
	if copied == nil {
		return codegen.ComposeAppUpdateRunAppStateUpdated, "updated without a copy", nil
	}

	return codegen.ComposeAppUpdateRunAppStateUpdated, "copy before the update kept (" + units.HumanSize(float64(copied.Bytes)) + ")", nil
}
