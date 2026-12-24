package v2

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// listComposeApps is a seam so tests need no Docker socket.
var listComposeApps = func(ctx echo.Context) (map[string]*service.ComposeApp, error) {
	return service.MyService.Compose().List(ctx.Request().Context())
}

// gpuGiven keeps the last list of the apps that have the card: every open dashboard asks each
// minute, and the answer costs a listing of all the apps.
var gpuGiven struct {
	sync.Mutex
	at   time.Time
	apps []codegen.GPUApp
}

const gpuGivenKept = 30 * time.Second

// gpuGivenApps lists the apps with a running container that was given the card, by title. Nil when
// the apps or the containers of one could not be read: the cards are still worth answering, and
// an empty list would say that no app has the card.
func gpuGivenApps(ctx echo.Context, host gpu.Host) *[]codegen.GPUApp {
	gpuGiven.Lock()
	defer gpuGiven.Unlock()
	if gpuGiven.apps != nil && time.Since(gpuGiven.at) < gpuGivenKept {
		apps := gpuGiven.apps // a copy: the answer is written after the lock is let go
		return &apps
	}

	apps, err := listComposeApps(ctx)
	if err != nil {
		logger.Error("failed to list the apps for those that have the GPU", zap.Error(err))
		return nil
	}
	given := []codegen.GPUApp{}
	for id, app := range apps {
		if app == nil {
			continue
		}
		has, err := service.GPUAppHasCard(ctx.Request().Context(), app, host)
		if err != nil {
			logger.Error("failed to inspect the containers of an app for the GPU", zap.Error(err), zap.String("name", id))
			return nil
		}
		if has {
			info, _ := app.StoreInfo(false)
			given = append(given, codegen.GPUApp{Id: id, Title: upgradableAppTitle(info, id)})
		}
	}
	sort.Slice(given, func(i, j int) bool {
		return strings.ToLower(given[i].Title) < strings.ToLower(given[j].Title)
	})
	gpuGiven.at, gpuGiven.apps = time.Now(), given
	return &given
}

// GetGPU says which graphics cards the host has and, with `app`, what each of its services
// has of them; without it, the apps that have a card (owner only).
func (a *AppManagement) GetGPU(ctx echo.Context, params codegen.GetGPUParams) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}

	host := service.GPUHost()
	data := codegen.GPU{Cards: make([]codegen.GPUCard, 0, len(host.Cards)), Usable: host.Usable()}
	for _, c := range host.Cards {
		data.Cards = append(data.Cards, codegen.GPUCard{Vendor: c.Vendor, Name: c.Name, Driver: c.Driver})
	}
	if reason := host.Reason(); reason != "" {
		r := codegen.GPUReason(reason)
		data.Reason = &r
	}

	if host.NVIDIA != "" {
		data.Nvidia = &codegen.GPUNvidia{State: codegen.GPUNvidiaState(host.NVIDIA)}
		if len(host.NVIDIACards) > 0 {
			cards := make([]codegen.GPUNvidiaCard, 0, len(host.NVIDIACards))
			choosable := true
			for _, c := range host.NVIDIACards {
				alone := host.GivesNvidiaCard(c.UUID)
				choosable = choosable && alone
				cards = append(cards, codegen.GPUNvidiaCard{Index: c.Index, Uuid: c.UUID, Name: c.Name, Alone: alone})
			}
			data.Nvidia.Cards, data.Nvidia.Choosable = &cards, &choosable
		}
	}

	if params.App != nil {
		apps, err := listComposeApps(ctx)
		if err != nil {
			message := err.Error()
			return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
		}

		app, ok := apps[*params.App]
		if !ok || app == nil {
			message := fmt.Sprintf("compose app `%s` not found", *params.App)
			return ctx.JSON(http.StatusNotFound, codegen.ResponseNotFound{Message: &message})
		}

		states := service.GPUServiceStates(ctx.Request().Context(), app, host)
		services := make(map[string]codegen.GPUServiceState, len(states))
		for name, state := range states {
			services[name] = codegen.GPUServiceState{State: codegen.GPUServiceStateState(state)}
		}
		data.Services = &services
	} else {
		data.Apps = gpuGivenApps(ctx, host)
	}

	return ctx.JSON(http.StatusOK, codegen.GPUOK{Data: &data})
}
