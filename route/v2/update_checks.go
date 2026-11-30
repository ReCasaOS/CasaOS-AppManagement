package v2

import (
	"encoding/json"
	"net/http"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/labstack/echo/v4"
)

func updateChecksOK(ctx echo.Context, app string) error {
	return ctx.JSON(http.StatusOK, codegen.UpdateChecksOK{Data: &codegen.UpdateChecks{Off: service.UpdateChecksOff.Has(app)}})
}

// GetUpdateChecks tells whether an app's updates are checked (owner only).
func (a *AppManagement) GetUpdateChecks(ctx echo.Context, app codegen.VisibilityApp) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}

	return updateChecksOK(ctx, app)
}

// SetUpdateChecks turns an app's update checks off or on again (owner only, CasaOS#171).
func (a *AppManagement) SetUpdateChecks(ctx echo.Context, app codegen.VisibilityApp) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}

	var body struct {
		Off *bool `json:"off"`
	}
	if !validAppName.MatchString(app) || json.NewDecoder(ctx.Request().Body).Decode(&body) != nil || body.Off == nil {
		message := "send JSON with off, true or false, for an app name of lowercase letters, digits, `-` and `_`"

		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	if err := service.SetUpdateChecks(app, *body.Off); err != nil {
		message := err.Error()

		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}

	return updateChecksOK(ctx, app)
}
