package v2

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// listComposeApps is a seam so tests need no Docker socket.
var listComposeApps = func(ctx echo.Context) (map[string]*service.ComposeApp, error) {
	return service.MyService.Compose().List(ctx.Request().Context())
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
	} else if apps, err := listComposeApps(ctx); err != nil {
		// the cards are still worth answering: `apps` stays absent
		logger.Error("failed to list the apps for those that have the GPU", zap.Error(err))
	} else {
		given := []codegen.GPUApp{}
		for id, app := range apps {
			if app == nil {
				continue
			}
			for _, state := range service.GPUServiceStates(ctx.Request().Context(), app, host) {
				if state == "active" {
					info, _ := app.StoreInfo(false)
					given = append(given, codegen.GPUApp{Id: id, Title: upgradableAppTitle(info, id)})
					break
				}
			}
		}
		sort.Slice(given, func(i, j int) bool {
			return strings.ToLower(given[i].Title) < strings.ToLower(given[j].Title)
		})
		data.Apps = &given
	}

	return ctx.JSON(http.StatusOK, codegen.GPUOK{Data: &data})
}
