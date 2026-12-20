package v2

import (
	"fmt"
	"net/http"
	"slices"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/model"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/ReCasaOS/CasaOS-Common/utils"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/labstack/echo/v4"
	"github.com/samber/lo"
	"go.uber.org/zap"
)

func (a *AppManagement) GetAppGrid(ctx echo.Context) error {
	owner, visible := isOwner(ctx), visibleFilter(ctx)

	// v2 Apps
	// the containers of each app, read once by the status and used again below
	containersByApp := map[string]map[string][]codegen.ContainerSummary{}
	// every compose container in one Docker list, not a list and an inspect per container for each app (CasaOS#223);
	// if that list fails, each app asks for its own as before
	listed, err := service.ListAllComposeContainers(ctx.Request().Context())
	if err != nil {
		logger.Error("failed to list the compose containers at once", zap.Error(err))
		listed = nil
	}
	composeAppsWithStoreInfo, err := composeAppsWithStoreInfo(ctx.Request().Context(), composeAppsWithStoreInfoOpts{
		checkIsUpdateAvailable: false,
		visible:                visible,
		containers:             containersByApp,
		listed:                 listed,
	})
	if err != nil {
		message := err.Error()
		logger.Error("failed to list compose apps with store info", zap.Error(err))
		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}

	// Read once, for two readers: the port an app with no `x-casaos` can be opened on,
	// and the list below that tells a loose container from one a compose app owns.
	// An app Docker could not answer about has no entry: it is not the whole grid, it only loses itself from these lists.
	composeAppContainers := []codegen.ContainerSummary{}
	for _, containerLists := range containersByApp {
		for _, containcontainerList := range containerLists {
			composeAppContainers = append(composeAppContainers, containcontainerList...)
		}
	}

	dashboardHidden := service.DashboardHidden.List()
	updateChecksOff := service.UpdateChecksOff.List()
	updateWithoutCopy := service.UpdateWithoutCopy.List()
	podmanApps := service.PodmanApps.List() // settled by the list of apps above
	v2AppGridItems := lo.FilterMap(lo.Values(composeAppsWithStoreInfo), func(app codegen.ComposeAppWithStoreInfo, i int) (codegen.WebAppGridItem, bool) {
		item, err := WebAppGridItemAdapterV2(&app)
		if err != nil {
			logger.Error("failed to adapt web app grid item", zap.Error(err), zap.String("app", app.Compose.Name))
			return codegen.WebAppGridItem{}, false
		}

		// A stack written by hand declares no web interface, so the card had nothing to
		// open. Docker knows which ports it publishes, and for most such stacks that is
		// the whole answer. Settings > Web UI still wins wherever it is filled in --
		// this only speaks when nothing else has, a hostname included.
		if wantsInferredPort(item) {
			composeApp := (*service.ComposeApp)(app.Compose)
			if port := inferWebUIPort(containersByApp[composeApp.Name], composeApp.MainServiceName()); port != "" {
				item.Port = &port
			}
		}

		if composeApp := (*service.ComposeApp)(app.Compose); composeApp != nil {
			if main := composeApp.App(composeApp.MainServiceName()); main != nil {
				item.Version, item.ReleaseNotes = appVersionOf(containersByApp[composeApp.Name][main.Name], main.Image)
			}
		}

		if item.Name != nil && slices.Contains(podmanApps, *item.Name) {
			item.Engine = lo.ToPtr(codegen.Podman)
			item.Built = nil // not rebuilt from here yet
			if owner {
				item.UpdateWithoutCopy = lo.ToPtr(true)
			}
		}
		if item.Name != nil && slices.Contains(dashboardHidden, *item.Name) {
			item.HiddenOnDashboard = lo.ToPtr(true)
		}
		// CasaOS#171: no badge of any kind, the newer versions' included, from the moment they are off
		if item.Name != nil && slices.Contains(updateChecksOff, *item.Name) {
			item.UpdateChecksOff = lo.ToPtr(true)
			item.UpdateAvailable = lo.ToPtr(false)
			item.NewerTags = nil
		}
		// the owner's menu: go back to the version before, update without a copy
		if owner && item.Name != nil {
			if m, _ := service.BeforeUpdateCopy(*item.Name); m != nil {
				item.BeforeUpdate = lo.ToPtr(true)
			}
			if slices.Contains(updateWithoutCopy, *item.Name) {
				item.UpdateWithoutCopy = lo.ToPtr(true)
			}
		}

		return *item, true
	})

	// v1 Apps
	casaOSApps, containers := service.MyService.Docker().GetContainerAppList(nil, nil, nil)

	v1AppGridItems := lo.FilterMap(*casaOSApps, func(app model.MyAppList, i int) (codegen.WebAppGridItem, bool) {
		item, err := WebAppGridItemAdapterV1(&app)
		if err != nil {
			logger.Error("failed to adapt web app grid item", zap.Error(err), zap.String("app", app.Name))
			return codegen.WebAppGridItem{}, false
		}
		return *item, app.ComposeProject == "" || visible(app.ComposeProject)
	})

	composeLoadErrors := composeLoadErrorCache{}
	containerAppGridItems := lo.FilterMap(*containers, func(app model.MyAppList, i int) (codegen.WebAppGridItem, bool) {
		// a container of a project hidden from the caller, one the compose list did not claim included;
		// a container no app owns is the owner's alone
		if app.ComposeProject == "" && !owner || app.ComposeProject != "" && !visible(app.ComposeProject) {
			return codegen.WebAppGridItem{}, false
		}

		if lo.ContainsBy(composeAppContainers, func(container codegen.ContainerSummary) bool { return container.ID == app.ID }) {
			// already exists as compose app, skipping...
			return codegen.WebAppGridItem{}, false
		}

		// check if this is a replacement container for a compose app when applying new settings or updating.
		//
		// we need this logic so that user does not see the temporary replacement container in the UI.
		{
			container, err := service.MyService.Docker().GetContainerByName(app.Name)
			if err != nil {
				logger.Error("failed to get container by name", zap.Error(err), zap.String("container", app.Name))
				return codegen.WebAppGridItem{}, false
			}

			// see recreateContainer() func from https://github.com/docker/compose/blob/v2/pkg/compose/convergence.go
			if replaceLabel, ok := container.Labels[api.ContainerReplaceLabel]; ok {
				if lo.ContainsBy(
					composeAppContainers,
					func(container codegen.ContainerSummary) bool {
						return container.ID == replaceLabel
					},
				) {
					// this is a replacement container for a compose app, skipping...
					return codegen.WebAppGridItem{}, false
				}
			}
		}

		item, err := WebAppGridItemAdapterContainer(&app)
		if err != nil {
			logger.Error("failed to adapt web app grid item", zap.Error(err), zap.String("app", app.Name))
			return codegen.WebAppGridItem{}, false
		}
		if app.ComposeProject != "" {
			item.ComposeLoadError = composeLoadErrors.of(app.ComposeProject, app.ComposeConfigFiles)
		}
		return *item, true
	})

	// merge v1 and v2 apps
	var appGridItems []codegen.WebAppGridItem
	appGridItems = append(appGridItems, v2AppGridItems...)
	appGridItems = append(appGridItems, lo.Filter(service.GitAppsWithoutContainers(lo.Keys(composeAppsWithStoreInfo)), func(item codegen.WebAppGridItem, _ int) bool {
		return item.Name == nil || visible(*item.Name)
	})...)
	appGridItems = append(appGridItems, v1AppGridItems...)
	appGridItems = append(appGridItems, containerAppGridItems...)

	return ctx.JSON(http.StatusOK, codegen.GetWebAppGridOK{
		Message: utils.Ptr("This data is for internal use ONLY - will not be supported for public use."),
		Data:    &appGridItems,
	})
}

func WebAppGridItemAdapterV2(composeAppWithStoreInfo *codegen.ComposeAppWithStoreInfo) (*codegen.WebAppGridItem, error) {
	if composeAppWithStoreInfo == nil {
		return nil, fmt.Errorf("v2 compose app is nil")
	}

	// validation
	composeApp := (*service.ComposeApp)(composeAppWithStoreInfo.Compose)
	if composeApp == nil {
		return nil, fmt.Errorf("failed to get compose app")
	}

	item := &codegen.WebAppGridItem{
		AppType: codegen.V2app,
		Name:    &composeApp.Name,
		Title: lo.ToPtr(map[string]string{
			common.DefaultLanguage: composeApp.Name,
		}),
		IsUncontrolled: utils.Ptr(false),

		// What an app is DOING is not part of its store info, and a stack written by
		// hand has no store info at all. Copying this inside the block below meant such
		// an app reached the dashboard with no status, which it reads as an app that is
		// not running and draws greyed out -- on a stack whose containers are all up.
		// The caller has already worked the status out from every container of every
		// service; it only has to survive the trip.
		Status: composeAppWithStoreInfo.Status,
		// the worst health check among its running containers, absent when none has one
		Health: composeAppWithStoreInfo.Health,

		// Read from the cache a check pass filled, so this stays a map lookup. Nil
		// until something has checked, which the dashboard renders as no badge
		// rather than as an app known to be current.
		UpdateAvailable: service.ImageUpdateAvailable(composeApp.Name),

		// from the git app's state file alone, absent for any other app
		Git: service.GitAppGrid(composeApp.Name),

		// its update is a rebuild: no registry holds its images
		Built: builtHere(composeApp),

		// from the last daily read of the registries' tags, absent when there is none
		NewerTags: newerTagsOf(composeApp),
	}

	composeAppStoreInfo := composeAppWithStoreInfo.StoreInfo
	if composeAppStoreInfo != nil {

		// item properties from store info
		item.Hostname = composeAppStoreInfo.Hostname
		item.Icon = &composeAppStoreInfo.Icon
		item.Index = &composeAppStoreInfo.Index
		item.Port = &composeAppStoreInfo.PortMap
		item.Scheme = composeAppStoreInfo.Scheme
		item.StoreAppID = composeAppStoreInfo.StoreAppID
		item.Title = &composeAppStoreInfo.Title
		item.IsUncontrolled = composeAppStoreInfo.IsUncontrolled
	}

	// The image is the compose file's, not the catalogue's, and the dashboard tells
	// an app by it (the Syncthing widget looks for syncthing/syncthing). Read inside
	// the block above, a stack written by hand, with no `x-casaos`, had none, and a
	// running Syncthing was offered for install. Not `*composeAppStoreInfo.Main`:
	// store info over an empty service list leaves Main nil, and that dereference
	// has the same shape as the one that took the whole service down on a compose
	// file with no `x-casaos`.
	mainApp := composeApp.App(composeApp.MainServiceName())
	if mainApp != nil {
		item.Image = &mainApp.Image
	}

	// item type
	itemAuthorType := composeApp.AuthorType()
	item.AuthorType = &itemAuthorType
	if composeAppWithStoreInfo.IsUncontrolled == nil {
		item.IsUncontrolled = utils.Ptr(false)
	} else {
		item.IsUncontrolled = composeAppWithStoreInfo.IsUncontrolled
	}

	return item, nil
}

func WebAppGridItemAdapterV1(app *model.MyAppList) (*codegen.WebAppGridItem, error) {
	if app == nil {
		return nil, fmt.Errorf("v1 app is nil")
	}

	item := &codegen.WebAppGridItem{
		AppType:  codegen.V1app,
		Name:     &app.ID,
		Status:   &app.State,
		Image:    &app.Image,
		Hostname: &app.Host,
		Icon:     &app.Icon,
		Index:    &app.Index,
		Port:     &app.Port,
		Scheme:   (*codegen.Scheme)(&app.Protocol),
		Title: &map[string]string{
			common.DefaultLanguage: app.Name,
		},
		IsUncontrolled: &app.IsUncontrolled,
	}

	return item, nil
}

func WebAppGridItemAdapterContainer(container *model.MyAppList) (*codegen.WebAppGridItem, error) {
	if container == nil {
		return nil, fmt.Errorf("container is nil")
	}

	// Everything known about it, because a container CasaOS did not install is
	// exactly the case where a name says nothing: Docker hands out `adoring_antonelli`,
	// and the image, the port and the age are the only things that identify it. All of
	// this was already in hand here and was being thrown away.
	item := &codegen.WebAppGridItem{
		AppType: codegen.Container,
		Name:    &container.ID,
		Status:  &container.State,
		Image:   &container.Image,
		Title: &map[string]string{
			common.DefaultLanguage: container.Name,
		},
		IsUncontrolled: &container.IsUncontrolled,
		Created:        &container.Created,
	}

	// Empty rather than absent for several of these, so only what is really known
	// reaches the dashboard: a port of "" drawn as a port is worse than no port.
	if container.OnPodman {
		item.Engine = lo.ToPtr(codegen.Podman)
	}
	if container.Port != "" {
		item.Port = &container.Port
	}
	if container.Icon != "" {
		item.Icon = &container.Icon
	}
	if container.Index != "" {
		item.Index = &container.Index
	}
	if container.Host != "" {
		item.Hostname = &container.Host
	}
	if container.Protocol != "" {
		item.Scheme = (*codegen.Scheme)(&container.Protocol)
	}

	// Set only when a compose project claims the container. It reaches this adapter
	// only when the compose list did not claim it -- which it silently does not for a
	// project whose config file cannot be loaded -- so `container` here does not mean
	// "belongs to no stack", and the dashboard has to be told which it is before it
	// offers an operation that would clone the container out of its project.
	if container.ComposeProject != "" {
		item.ComposeProject = &container.ComposeProject
	}

	return item, nil
}

// composeLoadErrorCache answers, once per project for one grid, why the compose list did not
// claim a stack. The list drops a project whose files do not load with nothing but a log line,
// so its containers reach the grid one by one, and the reason is what tells the owner what to
// change.
type composeLoadErrorCache map[string]*string

func (c composeLoadErrorCache) of(project, configFiles string) *string {
	if reason, ok := c[project]; ok {
		return reason
	}

	var reason *string
	if _, err := service.LoadComposeAppFromConfigFile(project, configFiles); err != nil {
		reason = lo.ToPtr(err.Error())
	}
	c[project] = reason

	return reason
}

// newerTagsOf is nil when the last pass found nothing for the app's images as they are
// now, so the field is left out.
func newerTagsOf(app *service.ComposeApp) *[]codegen.NewerTag {
	images := map[string]string{}
	for name, s := range app.Services {
		images[name] = s.Image
	}
	if found := service.NewerTagsOf(app.Name, images); len(found) > 0 {
		return &found
	}

	return nil
}

// builtHere is set for an app a rebuild updates, absent for any other.
func builtHere(composeApp *service.ComposeApp) *bool {
	if !service.BuiltHere(composeApp) {
		return nil
	}

	return utils.Ptr(true)
}
