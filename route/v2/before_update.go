package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/labstack/echo/v4"
	"github.com/samber/lo"
)

// The copy of an app taken before its update: what it holds, going back to it, dropping it,
// and the apps updated without one. The owner's only.

// ownerApp answers 403 for anyone but the owner and 400 for a name that is no app's (it ends
// in a path under the copies' root); ok lets the route go on.
func ownerApp(ctx echo.Context, app string) (ok bool, err error) {
	if !isOwner(ctx) {
		return false, forbidden(ctx)
	}
	if !validAppName.MatchString(app) {
		message := "an app name is lowercase letters, digits, `-` and `_`"
		return false, ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	return true, nil
}

// installedApp is the installed app, or nil once it has answered 404 or 500.
func installedApp(ctx echo.Context, app string) (*service.ComposeApp, error) {
	apps, err := service.MyService.Compose().List(ctx.Request().Context())
	if err != nil {
		message := err.Error()
		return nil, ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}
	composeApp, ok := apps[app]
	if !ok {
		message := fmt.Sprintf("compose app `%s` not found", app)
		return nil, ctx.JSON(http.StatusNotFound, codegen.ResponseNotFound{Message: &message})
	}

	return composeApp, nil
}

// GetBeforeUpdate is the app's copy, when one is complete, and whether its next update's fits.
func (a *AppManagement) GetBeforeUpdate(ctx echo.Context, app codegen.VisibilityApp) error {
	if ok, err := ownerApp(ctx, app); !ok {
		return err
	}
	composeApp, err := installedApp(ctx, app)
	if composeApp == nil {
		return err
	}

	view := codegen.BeforeUpdate{}
	m, err := service.BeforeUpdateCopy(app)
	if err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}
	if m != nil {
		view.Copy = &codegen.BeforeUpdateCopy{TakenAt: m.TakenAt, From: m.From, To: m.To, Bytes: m.Bytes, NotCovered: lo.Ternary(m.NotCovered == nil, []string{}, m.NotCovered)}
	}
	view.Room.Fits, view.Room.Bytes = service.BeforeUpdateRoomFor(ctx.Request().Context(), composeApp)

	return ctx.JSON(http.StatusOK, codegen.BeforeUpdateOK{Data: &view})
}

// RestoreBeforeUpdate goes back to the version before the app's last update, in the background.
func (a *AppManagement) RestoreBeforeUpdate(ctx echo.Context, app codegen.VisibilityApp) error {
	if ok, err := ownerApp(ctx, app); !ok {
		return err
	}
	composeApp, err := installedApp(ctx, app)
	if composeApp == nil {
		return err
	}

	if err := composeApp.StartRestoreBeforeUpdate(common.WithProperties(context.Background(), PropertiesFromQueryParams(ctx))); err != nil {
		if errors.Is(err, service.ErrNoCopyBeforeUpdate) {
			message := err.Error()
			return ctx.JSON(http.StatusNotFound, codegen.ResponseNotFound{Message: &message})
		}
		return conflictOrServerError(ctx, err)
	}

	message := fmt.Sprintf("compose app `%s` is going back to the version before its update", app)
	return ctx.JSON(http.StatusAccepted, codegen.ResponseOK{Message: &message})
}

// DeleteBeforeUpdate drops the app's copy and the tags that hold its images.
func (a *AppManagement) DeleteBeforeUpdate(ctx echo.Context, app codegen.VisibilityApp) error {
	if ok, err := ownerApp(ctx, app); !ok {
		return err
	}
	if err := service.DropBeforeUpdateCopy(ctx.Request().Context(), app); err != nil {
		return conflictOrServerError(ctx, err)
	}

	message := "OK"
	return ctx.JSON(http.StatusOK, codegen.ResponseOK{Message: &message})
}

func updateWithoutCopyOK(ctx echo.Context, app string) error {
	return ctx.JSON(http.StatusOK, codegen.UpdateWithoutCopyOK{Data: &codegen.UpdateWithoutCopy{On: service.UpdateWithoutCopy.Has(app)}})
}

// GetUpdateWithoutCopy tells whether the app's updates take no copy of its data.
func (a *AppManagement) GetUpdateWithoutCopy(ctx echo.Context, app codegen.VisibilityApp) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}

	return updateWithoutCopyOK(ctx, app)
}

// SetUpdateWithoutCopy turns the copy before the app's updates off, or on again.
func (a *AppManagement) SetUpdateWithoutCopy(ctx echo.Context, app codegen.VisibilityApp) error {
	if ok, err := ownerApp(ctx, app); !ok {
		return err
	}
	var body struct {
		On *bool `json:"on"`
	}
	if json.NewDecoder(ctx.Request().Body).Decode(&body) != nil || body.On == nil {
		message := "send JSON with on, true or false"
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}
	if err := service.UpdateWithoutCopy.Set(app, *body.On); err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}

	return updateWithoutCopyOK(ctx, app)
}
