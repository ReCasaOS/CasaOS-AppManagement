package v2

import (
	"fmt"
	"net/http"
	"slices"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/labstack/echo/v4"
)

// listComposeApps is a seam so tests need no Docker socket.
var listComposeApps = func(ctx echo.Context) (map[string]*service.ComposeApp, error) {
	return service.MyService.Compose().List(ctx.Request().Context())
}

// GetGPU says which graphics cards the host has and, with `app`, what each of its services
// has of them (owner only).
func (a *AppManagement) GetGPU(ctx echo.Context, params codegen.GetGPUParams) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}

	host := service.GPUHost()
	data := codegen.GPU{Cards: make([]codegen.GPUCard, 0, len(host.Cards)+len(host.Reserved)), Usable: host.Usable()}
	for _, c := range slices.Concat(host.Cards, host.Reserved) {
		card := codegen.GPUCard{Vendor: c.Vendor, Name: c.Name, Driver: c.Driver}
		if c.Reserved {
			card.Reserved = &c.Reserved
		}
		data.Cards = append(data.Cards, card)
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
		for name, s := range states {
			services[name] = codegen.GPUServiceState{State: codegen.GPUServiceStateState(s.State), UsesCard: s.UsesCard}
		}
		data.Services = &services
	}

	return ctx.JSON(http.StatusOK, codegen.GPUOK{Data: &data})
}
