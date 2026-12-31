package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/docker"
	pkg_utils "github.com/ReCasaOS/CasaOS-AppManagement/pkg/utils"
	"github.com/ReCasaOS/CasaOS-Common/utils"
	"github.com/ReCasaOS/CasaOS-Common/utils/file"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/bluele/gcache"
	"github.com/samber/lo"
	"go.uber.org/zap"
)

var ErrAppStoreSourceExists = fmt.Errorf("appstore source already exists")

type AppStoreManagement struct {
	isAppUpgradable      gcache.Cache
	defaultAppStore      AppStore
	isAppUpgrading       sync.Map
	onAppStoreRegister   []func(string) error
	onAppStoreUnregister []func(string) error
}

func (a *AppStoreManagement) AppStoreList() []codegen.AppStoreMetadata {
	return lo.Map(config.ServerInfo.AppStoreList, func(appStoreURL string, id int) codegen.AppStoreMetadata {
		appStore, err := AppStoreByURL(appStoreURL)
		if err != nil {
			logger.Error("failed to construct appstore", zap.Error(err), zap.String("appstoreURL", appStoreURL))
			return codegen.AppStoreMetadata{}
		}

		workDir, err := appStore.WorkDir()
		if err != nil {
			logger.Error("failed to get appstore workdir", zap.Error(err), zap.String("appstoreURL", appStoreURL))
			return codegen.AppStoreMetadata{}
		}

		storeRoot, err := StoreRoot(workDir)
		if err != nil {
			logger.Error("failed to get appstore storeRoot", zap.Error(err), zap.String("appstoreURL", appStoreURL))
			storeRoot = "internal error - store root not found"
		}

		return codegen.AppStoreMetadata{
			ID:        &id,
			URL:       &appStoreURL,
			StoreRoot: &storeRoot,
		}
	})
}

func (a *AppStoreManagement) OnAppStoreRegister(fn func(string) error) {
	a.onAppStoreRegister = append(a.onAppStoreRegister, fn)
}

func (a *AppStoreManagement) OnAppStoreUnregister(fn func(string) error) {
	a.onAppStoreUnregister = append(a.onAppStoreUnregister, fn)
}

func (a *AppStoreManagement) ChangeGlobal(key string, value string) error {
	// the file holds one line per variable, key=value: what it could not give back as it was is refused
	if strings.ContainsAny(key, "=\r\n") || strings.ContainsAny(value, "\r\n") {
		return errors.New("the key must not contain '=' or a line break, and the value no line break")
	}
	config.SetGlobal(key, value)

	go func() {
		if err := config.SaveGlobal(); err != nil {
			logger.Error("failed to save global env", zap.Error(err), zap.String("key", key)) // not the value: it may be a secret
			return
		}
	}()

	return nil
}

func (a *AppStoreManagement) DeleteGlobal(key string) error {
	config.DeleteGlobal(key)

	go func() {
		if err := config.SaveGlobal(); err != nil {
			logger.Error("failed to delete global env", zap.Error(err), zap.String("key", key))
			return
		}
	}()

	return nil
}

func (a *AppStoreManagement) RegisterAppStore(ctx context.Context, appstoreURL string, callbacks ...func(*codegen.AppStoreMetadata)) error {
	// check if appstore already exists
	for _, url := range config.ServerInfo.AppStoreList {
		if strings.EqualFold(url, appstoreURL) {
			return ErrAppStoreSourceExists
		}
	}

	appstore, err := AppStoreByURL(appstoreURL)
	if err != nil {
		return err
	}

	go func() {
		go PublishEventWrapper(ctx, common.EventTypeAppStoreRegisterBegin, nil)

		defer PublishEventWrapper(ctx, common.EventTypeAppStoreRegisterEnd, nil)

		var err error

		defer func() {
			if err == nil {
				return
			}

			PublishEventWrapper(ctx, common.EventTypeAppStoreRegisterError, map[string]string{
				common.PropertyTypeMessage.Name: err.Error(),
			})
		}()

		if err = appstore.UpdateCatalog(); err != nil {
			logger.Error("failed to update appstore catalog", zap.Error(err), zap.String("appstoreURL", appstoreURL))

			return
		}

		// if everything is good, add to the list
		config.ServerInfo.AppStoreList = append(config.ServerInfo.AppStoreList, appstoreURL)

		if err = config.SaveSetup(); err != nil {
			logger.Error("failed to save appstore list", zap.Error(err), zap.String("appstoreURL", appstoreURL))
			return
		}

		for _, fn := range a.onAppStoreRegister {
			if err := fn(appstoreURL); err != nil {
				logger.Error("failed to run onAppStoreRegister", zap.Error(err), zap.String("appstoreURL", appstoreURL))
			}
		}

		appStoreMetadata := &codegen.AppStoreMetadata{
			ID:  utils.Ptr(len(config.ServerInfo.AppStoreList) - 1),
			URL: &appstoreURL,
		}

		for _, callback := range callbacks {
			callback(appStoreMetadata)
		}
	}()

	return nil
}

// TODO: refactor the function and above function
func (a *AppStoreManagement) RegisterAppStoreSync(ctx context.Context, appstoreURL string, callbacks ...func(*codegen.AppStoreMetadata)) error {
	// check if appstore already exists
	for _, url := range config.ServerInfo.AppStoreList {
		if strings.EqualFold(url, appstoreURL) {
			return ErrAppStoreSourceExists
		}
	}

	appstore, err := AppStoreByURL(appstoreURL)
	if err != nil {
		return err
	}

	go PublishEventWrapper(ctx, common.EventTypeAppStoreRegisterBegin, nil)

	defer PublishEventWrapper(ctx, common.EventTypeAppStoreRegisterEnd, nil)

	defer func() {
		if err == nil {
			return
		}

		PublishEventWrapper(ctx, common.EventTypeAppStoreRegisterError, map[string]string{
			common.PropertyTypeMessage.Name: err.Error(),
		})
	}()

	if err = appstore.UpdateCatalog(); err != nil {
		logger.Error("failed to update appstore catalog", zap.Error(err), zap.String("appstoreURL", appstoreURL))

		return err
	}

	// if everything is good, add to the list
	config.ServerInfo.AppStoreList = append(config.ServerInfo.AppStoreList, appstoreURL)

	if err = config.SaveSetup(); err != nil {
		logger.Error("failed to save appstore list", zap.Error(err), zap.String("appstoreURL", appstoreURL))
		return err
	}

	for _, fn := range a.onAppStoreRegister {
		if err := fn(appstoreURL); err != nil {
			logger.Error("failed to run onAppStoreRegister", zap.Error(err), zap.String("appstoreURL", appstoreURL))
		}
	}

	appStoreMetadata := &codegen.AppStoreMetadata{
		ID:  utils.Ptr(len(config.ServerInfo.AppStoreList) - 1),
		URL: &appstoreURL,
	}

	for _, callback := range callbacks {
		callback(appStoreMetadata)
	}

	return nil
}

func (a *AppStoreManagement) UnregisterAppStore(appStoreID uint) error {
	if appStoreID >= uint(len(config.ServerInfo.AppStoreList)) {
		return fmt.Errorf("appstore id %d out of range", appStoreID)
	}

	appStoreURL := config.ServerInfo.AppStoreList[appStoreID]

	// remove appstore from list
	{
		config.ServerInfo.AppStoreList = append(config.ServerInfo.AppStoreList[:appStoreID], config.ServerInfo.AppStoreList[appStoreID+1:]...)

		if err := config.SaveSetup(); err != nil {
			return err
		}
	}

	// remove appstore workdir
	{
		appStore, err := AppStoreByURL(appStoreURL)
		if err != nil {
			return err
		}

		workdir, err := appStore.WorkDir()
		if err != nil {
			logger.Error("error while getting appstore workdir", zap.Error(err), zap.String("url", appStoreURL))
		}

		if len(workdir) != 0 {
			if err := file.RMDir(workdir); err != nil {
				logger.Error("error while removing appstore workdir", zap.Error(err), zap.String("workdir", workdir))
			}
		}
	}

	for _, fn := range a.onAppStoreUnregister {
		if err := fn(appStoreURL); err != nil {
			return err
		}
	}
	return nil
}

// registeredAppStores is the stores in the order of the configuration file, the order they
// were added in. An app several stores publish is the first one's, for every reader: a map
// here gave a random store at each lookup, so an update could be checked against one store
// and written from another (CasaOS#427, CasaOS#430).
func (a *AppStoreManagement) registeredAppStores() []AppStore {
	appStores := []AppStore{}
	for _, appStoreURL := range config.ServerInfo.AppStoreList {
		appStore, err := AppStoreByURL(appStoreURL)
		if err != nil {
			logger.Error("failed to construct appstore", zap.Error(err), zap.String("appstoreURL", appStoreURL))
			continue
		}
		appStores = append(appStores, appStore)
	}

	return appStores
}

// AppStore interface
func (a *AppStoreManagement) CategoryMap() (map[string]codegen.CategoryInfo, error) {
	allFailed := true

	categoryMap := map[string]codegen.CategoryInfo{}
	for _, appStore := range a.registeredAppStores() {
		c, err := appStore.CategoryMap()
		if err != nil {
			logger.Error("error while loading category map", zap.Error(err))
			continue
		}

		allFailed = false

		for name, category := range c {
			if _, ok := categoryMap[name]; !ok {
				categoryMap[name] = category
			}
		}
	}

	if allFailed {
		logger.Info("all appstores failed to load category map, using default")

		var err error
		categoryMap, err = a.defaultAppStore.CategoryMap()
		if err != nil {
			return nil, err
		}
	}

	for name, category := range categoryMap {
		category.Count = utils.Ptr(0)
		categoryMap[name] = category
	}

	catalog, err := a.Catalog()
	if err != nil {
		return nil, err
	}

	for _, app := range catalog {
		// count what the list endpoint actually returns, which is architecture-filtered
		if !app.SupportsArchitecture(pkg_utils.GetCPUArch()) {
			continue
		}

		storeInfo, err := app.StoreInfo(false)
		if err != nil {
			continue
		}

		category, ok := categoryMap[storeInfo.Category]
		if !ok {
			continue
		}

		category.Count = lo.ToPtr(*category.Count + 1)

		categoryMap[storeInfo.Category] = category
	}

	return categoryMap, nil
}

func (a *AppStoreManagement) Recommend() ([]string, error) {
	allFailed := true

	recommend := []string{}
	for _, appStore := range a.registeredAppStores() {
		r, err := appStore.Recommend()
		if err != nil {
			logger.Error("error while getting appstore recommend", zap.Error(err))
			continue
		}

		allFailed = false
		recommend = lo.Union(recommend, r)
	}

	if !allFailed {
		return recommend, nil
	}

	logger.Info("No appstore registered")
	if a.defaultAppStore == nil {
		logger.Info("WARNING - no default appstore")
		return nil, nil
	}

	logger.Info("Using default appstore")
	recommend, err := a.defaultAppStore.Recommend()
	if err != nil {
		logger.Error("error while getting default appstore recommend list", zap.Error(err))
		return nil, err
	}

	return recommend, nil
}

func (a *AppStoreManagement) Catalog() (map[string]*ComposeApp, error) {
	catalog := map[string]*ComposeApp{}

	allFailed := true

	for _, appStore := range a.registeredAppStores() {

		c, err := appStore.Catalog()
		if err != nil {
			logger.Error("error while getting appstore catalog", zap.Error(err))
			continue
		}

		allFailed = false
		for storeAppID, composeApp := range c {
			if _, ok := catalog[storeAppID]; !ok {
				catalog[storeAppID] = composeApp
			}
		}
	}

	if !allFailed {
		return catalog, nil
	}

	logger.Info("No appstore registered")
	if a.defaultAppStore == nil {
		logger.Info("WARNING - no default appstore")
		return map[string]*ComposeApp{}, nil
	}

	logger.Info("Using default appstore")
	catalog, err := a.defaultAppStore.Catalog()
	if err != nil {
		return map[string]*ComposeApp{}, err
	}

	return catalog, nil
}

func (a *AppStoreManagement) UpdateCatalog() error {
	// reload config.
	// the appstore may be change in runtime.
	config.ReloadConfig()

	for _, url := range config.ServerInfo.AppStoreList {
		appStore, err := AppStoreByURL(url)
		if err == nil {
			err = appStore.UpdateCatalog()
		}
		if err != nil {
			logger.Error("error while updating catalog for app store", zap.Error(err), zap.String("url", url))
		}
	}

	// clean cache
	a.isAppUpgradable.Purge()

	return nil
}

func (a *AppStoreManagement) ComposeApp(id string) (*ComposeApp, error) {
	for _, appStore := range a.registeredAppStores() {
		composeApp, appErr := appStore.ComposeApp(id)
		if appErr != nil {
			logger.Error("error while getting appstore compose app", zap.Error(appErr))
			continue
		}

		if composeApp != nil {
			return composeApp, nil
		}
	}

	logger.Info("app not found in any appstore", zap.String("id", id))

	if a.defaultAppStore == nil {
		logger.Info("WARNING - no default appstore")
		return nil, nil
	}

	logger.Info("Using default appstore")

	composeApp, err := a.defaultAppStore.ComposeApp(id)
	if err != nil {
		return nil, err
	}

	return composeApp, nil
}

func (a *AppStoreManagement) WorkDir() (string, error) {
	panic("not implemented and will never be implemented - this is a virtual appstore")
}

// updateAnswer is one app's decision together with the reason an update is not on
// offer. Both are cached, because a refusal with nothing to show for it is the
// reported symptom: a button that will not act and a screen that says nothing.
type updateAnswer struct {
	available bool
	reason    string
}

func (a *AppStoreManagement) IsUpdateAvailable(composeApp *ComposeApp) bool {
	available, _ := a.UpdateAvailability(composeApp)
	return available
}

// UpdateAvailability is IsUpdateAvailable plus why not. The reason is empty when an
// update is on offer and when the app is simply current; it is filled only when the
// catalogue holds something this app must not be given -- an older image for one of
// its services, a service an update cannot create, a pair of tags nothing can order.
func (a *AppStoreManagement) UpdateAvailability(composeApp *ComposeApp) (bool, string) {
	storeID := composeApp.Name
	if value, err := a.isAppUpgradable.Get(storeID); err == nil {
		answer, ok := value.(updateAnswer)
		if !ok {
			logger.Error("invalid type in cache", zap.String("storeID", storeID), zap.Any("value", value))
			return false, ""
		}

		return answer.available, answer.reason
	}

	isUpdate, reason, err := a.isUpdateAvailable(composeApp)
	if err != nil {
		logger.Error("failed to check if update is available", zap.Error(err))
		return false, ""
	}
	_ = a.isAppUpgradable.Set(storeID, updateAnswer{available: isUpdate, reason: reason})

	return isUpdate, reason
}

// UpdateChecksOffReason is the answer for an app the owner took out of the update checks.
const UpdateChecksOffReason = "its update checks are off: turn them on to update it"

func (a *AppStoreManagement) isUpdateAvailable(composeApp *ComposeApp) (bool, string, error) {
	// the badge, Update all, the nights and the app's own button all ask here (CasaOS#171)
	if UpdateChecksOff.Has(composeApp.Name) {
		return false, UpdateChecksOffReason, nil
	}

	// A stack somebody wrote by hand carries no `x-casaos`, and one adopted from
	// elsewhere may carry one that names no store app. Neither is a failure to answer:
	// both mean there is no catalogue entry to compare against, which is the same
	// answer as a store app id the catalogue no longer holds, handled below.
	//
	// Giving up here instead was how an app could wear the update badge and be told
	// `is up to date` by the button in the same breath: the badge comes from the image
	// check, and this never reached it.
	storeAppID, err := composeApp.CatalogueAppID()
	if err != nil {
		logger.Error("failed to get store info of compose app, thus no update available", zap.Error(err))
		return false, "", nil
	}

	if storeAppID == "" {
		available, reason := imageAnswer(composeApp)
		return available, reason, nil
	}

	storeComposeApp, err := a.ComposeApp(storeAppID)
	if err != nil {
		logger.Error("failed to get store compose app, thus no update available", zap.Error(err))
		return false, "", err
	}

	// No catalogue entry, so there is nothing to compare a tag against and the update
	// would be a re-pull of the tags this app already names. The image check is the
	// whole answer. This used to be a flat no, which is why an imported app could
	// never update.
	if storeComposeApp == nil {
		available, reason := imageAnswer(composeApp)
		return available, reason, nil
	}

	return a.IsUpdateAvailableWith(composeApp, storeComposeApp)
}

// imageAnswer is the image check's answer for an app with no catalogue entry, minus the
// images that check is known to get wrong: the blacklist holds on this path too.
func imageAnswer(composeApp *ComposeApp) (bool, string) {
	for _, name := range sortedServiceNames(composeApp.Services) {
		if image := composeApp.Services[name].Image; lo.Contains(NoUpdateBlacklist, image) {
			return false, blacklistedReason(image)
		}
	}

	if why := behindRunningReason(composeApp, nil); why != "" {
		return false, why
	}

	return imageUpdatable(composeApp.Name), ""
}

func blacklistedReason(image string) string {
	return fmt.Sprintf("%s cannot be compared against its registry, so no update is offered for it", image)
}

// the patch is have no choice
// the digest compare is not work for these images
// I don't know why, but I have to do this
// I will remove the patch after I rewrite the digest compare
var NoUpdateBlacklist = []string{
	"johnguan/stable-diffusion-webui:latest",
}

// IsUpdateAvailableWith decides an update SERVICE BY SERVICE, because that is what an
// update writes: every service the catalogue names takes the catalogue's image.
//
// It is on offer when no service would go backwards and something would actually
// change -- the catalogue names an image this app does not run, or the registries say
// an image it does run has moved. Reading the MAIN service's tag alone made a
// catalogue that bumps only a sidecar invisible, which is what froze the multi-service
// stacks; and demanding every image be identical before believing the registries threw
// their answer away over any difference at all, including a service the owner added
// by hand.
//
// It answers with a reason whenever it refuses, because "no update, and nothing on
// screen saying why" is indistinguishable from a broken button.
func (a *AppStoreManagement) IsUpdateAvailableWith(composeApp *ComposeApp, storeComposeApp *ComposeApp) (bool, string, error) {
	// The catalogue has grown a service this app does not run. updatedComposeYAML
	// refuses exactly this, so offering the update here would badge a button that can
	// only fail -- the two halves ask the same question, in the same words.
	if missing := servicesUpdateCannotCreate(composeApp.Services, storeComposeApp.Services); len(missing) > 0 {
		return false, fmt.Sprintf("the app store version of %s adds services this app does not have (%s), and an update cannot create them",
			composeApp.Name, strings.Join(missing, ", ")), nil
	}

	if why := behindRunningReason(composeApp, storeComposeApp); why != "" {
		return false, why, nil
	}

	changed := false
	// why nothing is offered when a service is kept on an image of the owner's own
	kept := ""

	// sorted, so an app with two reasons to refuse always gives the same one
	for _, name := range sortedServiceNames(composeApp.Services) {
		service := composeApp.Services[name]

		// The digest comparison is wrong for these images and it is the only thing
		// that could offer an update for one, so a blacklisted image anywhere in the
		// app is a flat no.
		if lo.Contains(NoUpdateBlacklist, service.Image) {
			return false, blacklistedReason(service.Image), nil
		}

		storeService, ok := storeComposeApp.Services[name]
		if !ok {
			// The owner's own service -- a VPN sidecar wired in by hand, a companion
			// container. The catalogue says nothing about it and an update leaves it
			// alone, so it can neither offer an update nor block one.
			continue
		}

		if storeService.Image == service.Image {
			continue
		}

		// The images differ, but an update would not write this one: a tag
		// republished under the same name keeps the local reference (see
		// updateWritesStoreImage). Counting it as a change badged an app whose file
		// the update then left exactly as it was, so the badge came back for ever.
		if !updateWritesStoreImage(service.Image, storeService.Image) {
			if kept == "" && !sameRepository(service.Image, storeService.Image) {
				kept = fmt.Sprintf("service %s runs %s, from another repository than the app store's %s, and an update keeps the image the owner chose",
					name, service.Image, storeService.Image)
			}
			continue
		}

		if why := backwardsReason(service.Image, storeService.Image); why != "" {
			// Applying this catalogue would write an older -- or an unorderable --
			// image over this service. An update is all services at once, so there is
			// no partial one to offer, and an older sidecar that starts and migrates
			// in place takes the data with it.
			return false, fmt.Sprintf("service %s: %s", name, why), nil
		}

		changed = true
	}

	if changed {
		return true, "", nil
	}

	// The catalogue names every image this app already runs, so an update would
	// re-pull them rather than move the app anywhere. Whether that fetches anything is
	// a question only a registry can answer, and the image check asked it -- of the
	// containers this app is RUNNING, which no comparison against the file on disk can
	// see. It is also the whole answer for a tag like `latest`, republished under the
	// same name where comparing tags sees nothing move.
	if imageUpdatable(composeApp.Name) {
		return true, "", nil
	}

	return false, kept, nil
}

// backwardsReason says why storeImage must not be written over localImage by an update,
// or "" when it may be. The offer asks it, and the write again (updatedComposeYAML).
//
// An update overwrites the installed image with the catalogue's, in whichever
// direction that moves the version, so a catalogue that has fallen behind what is
// installed must not be offered -- that is what downgraded apps. A pair that nothing
// can order is refused for the same reason: guessing "not backwards" there is what
// wrote linuxserver.io's `...-ls100` over a running `...-ls123`. Refusing is
// recoverable (the tag can be edited); a rollback that starts and migrates in place is
// not.
func backwardsReason(localImage, storeImage string) string {
	localTag, localPinned := tagOf(localImage)
	storeTag, storePinned := tagOf(storeImage)

	// A reference pinned by digest alone has no tag to order, and the same tag is no
	// move. Neither is a version going backwards. (Another repository never gets here:
	// an update keeps it, see updateWritesStoreImage.)
	if localTag == "" || storeTag == "" || localTag == storeTag {
		return ""
	}

	order, ordered := compareTags(storeTag, localTag)

	switch {
	case !ordered && (localPinned || storePinned):
		// A digest pin was never ordered before CasaOS#292: only a tag that shows the
		// catalogue behind refuses it, so pins nothing can order are offered as before.
		return ""
	case !ordered:
		return fmt.Sprintf("the app store names %s where this app runs %s, and nothing orders those two tags, so an update cannot tell an upgrade from a rollback", storeImage, localImage)
	case order < 0:
		return fmt.Sprintf("the app store is on %s, behind the %s this app runs", storeImage, localImage)
	default:
		return ""
	}
}

// behindRunningReason says why the update must not be offered when it would put a service
// behind the version its container runs, or "" when it would not. A nil store is an app with
// no catalogue entry.
//
// The compose file is not always what runs: a tool that updates containers by itself replaces
// the container and leaves the file on the old version. A catalogue ahead of the file and
// behind the container was then an update: with the file on Syncthing 1.28.0 and the catalogue
// on 1.29.0, it replaced a running 2.1.7 by 1.29.0, which cannot read the newer configuration.
// A catalogue level with the file was one too: what its tag publishes is not what runs.
// A pair of tags nothing can order says nothing here: backwardsReason has its own answer.
func behindRunningReason(composeApp, storeComposeApp *ComposeApp) string {
	// the update of a git app writes its own file back, whatever the store names (composeYAMLForUpdate)
	if isGitApp(composeApp.Name) {
		storeComposeApp = nil
	}
	targets := targetImages(composeApp, nil, storeComposeApp)
	for _, name := range sortedServiceNames(composeApp.Services) {
		for _, running := range runningReferences(composeApp.Name, name) {
			if behind(targets[name], running) {
				return fmt.Sprintf("service %s: the update would install %s, behind the %s its container runs", name, targets[name], running)
			}
		}
	}

	return ""
}

// behind says that both images are of one repository and that a's tag is a version before b's.
func behind(a, b string) bool {
	if !sameRepository(a, b) {
		return false
	}
	aTag, _ := tagOf(a)
	bTag, _ := tagOf(b)
	if aTag == "" || bTag == "" || inSeries(bTag, aTag) {
		return false
	}
	order, ordered := compareTags(aTag, bTag)

	return ordered && order < 0
}

// inSeries says that series is a whole series of versions and tag one of them: `6.4` is not
// behind `6.4.2`, it may be on a later one by now. Nor is `v6.4`, or `15-alpine3` behind
// `15.4-alpine3.20`.
func inSeries(tag, series string) bool {
	within := func(part, of string) bool { return part == of || strings.HasPrefix(part, of+".") }
	number, variant, _ := strings.Cut(strings.TrimPrefix(tag, "v"), "-")
	seriesNumber, seriesVariant, _ := strings.Cut(strings.TrimPrefix(series, "v"), "-")

	return within(number, seriesNumber) && (seriesVariant == "" || within(variant, seriesVariant))
}

// tagOf is a reference's tag, read before the digest that pins it, and whether a digest
// pins it. Big Bear pins Home Assistant as `…:2026.11.0@sha256:…`, which
// docker.ExtractImageAndTag answers with no tag at all, so a catalogue behind the
// running version was offered and written over it (CasaOS#292). A reference pinned by
// digest alone has no tag: "".
func tagOf(ref string) (string, bool) {
	name, _, pinned := strings.Cut(ref, "@")
	if !pinned {
		_, tag := docker.ExtractImageAndTag(ref)
		return tag, false
	}

	// a colon after the last slash starts a tag; before it, it is the port of a registry
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		return name[colon+1:], true
	}

	return "", true
}

// compareTags orders two tags, and says whether it could at all.
func compareTags(a, b string) (int, bool) {
	if a == b {
		return 0, true
	}

	aVersion, aErr := semver.NewVersion(a)
	bVersion, bErr := semver.NewVersion(b)

	if aErr == nil && bErr == nil {
		// Same upstream version, different build suffix. SemVer orders prerelease
		// identifiers letter by letter, so `ls99` sorts above `ls124` -- and
		// linuxserver.io, whose images are most of what a home server runs, crosses
		// that boundary at every hundredth build. Compare the digit runs as numbers,
		// and where they say nothing (`alpha` against `beta`) let SemVer order them.
		if aVersion.Prerelease() != "" && bVersion.Prerelease() != "" &&
			aVersion.Major() == bVersion.Major() &&
			aVersion.Minor() == bVersion.Minor() &&
			aVersion.Patch() == bVersion.Patch() {
			if order, ordered := naturalCompare(aVersion.Prerelease(), bVersion.Prerelease()); ordered {
				return order, true
			}
		}

		return aVersion.Compare(bVersion), true
	}

	// SemVer parses neither `1.40.2.8395-c67dce28e-ls123` nor any other four-component
	// tag, which is precisely what linuxserver.io ships -- the vendor the -lsNN
	// ordering above was written for. Two tags that both open with a version number
	// are compared run by run instead, digits as numbers.
	aNumeric, aOK := versionLike(a)
	bNumeric, bOK := versionLike(b)
	if aOK && bOK {
		return naturalCompare(aNumeric, bNumeric)
	}

	// `stable` against `nightly`, a codename, a channel: not versions, and nothing
	// here can say which of two words came first.
	return 0, false
}

// versionLike strips a leading `v` and reports whether what is left opens with a
// number, which is as much of a version as a tag has to look like to be compared with
// another one.
func versionLike(tag string) (string, bool) {
	tag = strings.TrimPrefix(tag, "v")

	return tag, tag != "" && isDigit(tag[0])
}

// naturalCompare orders two strings with runs of digits compared as numbers rather
// than character by character, so `ls2` sorts below `ls10`.
//
// The second return is false when the two first differ somewhere that is not a
// number -- a commit hash, a channel name -- where the order of the characters says
// nothing about which build came first.
func naturalCompare(a, b string) (int, bool) {
	for a != "" && b != "" {
		if isDigit(a[0]) && isDigit(b[0]) {
			adigits, bdigits := digitRun(a), digitRun(b)
			if cmp := compareNumbers(adigits, bdigits); cmp != 0 {
				return cmp, true
			}
			a, b = a[len(adigits):], b[len(bdigits):]

			continue
		}

		if a[0] != b[0] {
			return 0, false
		}
		a, b = a[1:], b[1:]
	}

	switch {
	case len(a) == len(b):
		return 0, true
	case len(a) < len(b):
		return -1, true
	default:
		return 1, true
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func digitRun(s string) string {
	i := 0
	for i < len(s) && isDigit(s[i]) {
		i++
	}

	return s[:i]
}

// compareNumbers compares two runs of digits by value, without converting them: a
// build number long enough to overflow is still a build number.
func compareNumbers(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}

		return 1
	}

	return strings.Compare(a, b)
}

func (a *AppStoreManagement) IsUpdating(appID string) bool {
	_, ok := a.isAppUpgrading.Load(appID)
	return ok
}

func (a *AppStoreManagement) StartUpgrade(appID string) {
	a.isAppUpgrading.Store(appID, struct{}{})
}

// ForgetUpgradable drops one app's cached answer so the next question is asked
// afresh. An hour of cache is right for a list rendered in the background and wrong
// immediately after someone pressed a button with the word "check" on it.
func (a *AppStoreManagement) ForgetUpgradable(appID string) {
	a.isAppUpgradable.Remove(appID)
}

func (a *AppStoreManagement) FinishUpgrade(appID string) {
	a.isAppUpgrading.Delete(appID)
	a.isAppUpgradable.Remove(appID)
}

func NewAppStoreManagement() *AppStoreManagement {
	defaultAppStore, err := NewDefaultAppStore()
	if err != nil {
		fmt.Printf("error while loading default appstore: %s\n", err.Error())
	}

	appStoreManagement := &AppStoreManagement{
		defaultAppStore: defaultAppStore,
		isAppUpgradable: gcache.New(100).LRU().Expiration(1 * time.Hour).Build(),
		isAppUpgrading:  sync.Map{},
	}

	return appStoreManagement
}
