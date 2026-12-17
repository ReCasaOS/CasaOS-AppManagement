package v2

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/labstack/echo/v4"
)

// What an app's update would fix, looked at without taking it. The owner's only.

// GetUpdateCheck is the app's last check.
func (a *AppManagement) GetUpdateCheck(ctx echo.Context, app codegen.VisibilityApp) error {
	if ok, err := ownerApp(ctx, app); !ok {
		return err
	}
	check := service.UpdateCheckOf(app)

	return ctx.JSON(http.StatusOK, codegen.UpdateCheckOK{Data: &check})
}

// StartUpdateCheck downloads the images of the app's update and compares them, in the background.
func (a *AppManagement) StartUpdateCheck(ctx echo.Context, app codegen.VisibilityApp) error {
	if ok, err := ownerApp(ctx, app); !ok {
		return err
	}
	composeApp, err := installedComposeApp(ctx, app)
	if composeApp == nil {
		return err
	}

	if err := composeApp.StartUpdateCheck(); err != nil {
		message := err.Error()
		if errors.Is(err, service.ErrNoScanModule) {
			return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
		}
		return conflictOrServerError(ctx, err)
	}

	message := fmt.Sprintf("the update of compose app `%s` is being checked", app)
	return ctx.JSON(http.StatusAccepted, codegen.ResponseOK{Message: &message})
}
