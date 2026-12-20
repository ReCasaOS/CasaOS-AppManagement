package v2

import (
	"net/http"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/labstack/echo/v4"
)

// listEngines is a seam so tests do not reach an engine.
var listEngines = engine.List

// GetEngines lists the container engines of the box (owner only).
func (a *AppManagement) GetEngines(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	data := []codegen.ContainerEngine{}
	for _, e := range listEngines(ctx.Request().Context()) {
		lacks := []codegen.ContainerEngineLacks{}
		for _, l := range e.Lacks {
			lacks = append(lacks, codegen.ContainerEngineLacks(l))
		}
		data = append(data, codegen.ContainerEngine{
			Kind:       codegen.ContainerEngineKind(e.Kind),
			Running:    e.Running,
			Default:    e.Default,
			Version:    e.Version,
			ApiVersion: e.APIVersion,
			Lacks:      lacks,
		})
	}
	return ctx.JSON(http.StatusOK, codegen.EnginesOK{Data: &data})
}
