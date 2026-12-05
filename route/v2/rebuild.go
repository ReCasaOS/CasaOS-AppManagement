package v2

import (
	"context"
	"errors"
	"net/http"

	"github.com/ReCasaOS/CasaOS-Common/utils"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/restic"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
)

// rebuilder is this box's.
func rebuilder() service.Rebuilder {
	return service.NewRebuilder(restic.NewRouter(), service.MyService.Docker(), installFromBackup,
		func(ctx context.Context) (map[string]*service.ComposeApp, error) {
			return service.MyService.Compose().List(ctx)
		})
}

func destinationNames() ([]string, error) { return rclone.NewClient().Destinations() }

func rebuildOK(ctx echo.Context, message string, data interface{}) error {
	return ctx.JSON(http.StatusOK, map[string]interface{}{"message": message, "data": data})
}

func (a *AppManagement) CheckRebuild(ctx echo.Context, params codegen.CheckRebuildParams) error {
	if params.Destination == "" {
		return backupBadRequest(ctx, service.ErrRestoreNeedsDestination)
	}
	apps, err := service.MyService.Compose().List(ctx.Request().Context())
	if err != nil {
		return backupError(ctx, err)
	}
	installed := map[string]bool{}
	for name := range apps {
		installed[name] = true
	}
	check, err := service.CheckRebuild(ctx.Request().Context(), restic.NewRouter(), params.Destination, installed)
	switch {
	case errors.Is(err, service.ErrNoBoxBackup), errors.Is(err, service.ErrRepositoryLocked):
		return backupBadRequest(ctx, err)
	case err != nil:
		return backupError(ctx, err)
	}

	return rebuildOK(ctx, "OK", check)
}

func (a *AppManagement) GetRebuild(ctx echo.Context) error {
	job, err := service.LoadRebuild()
	if err != nil {
		return backupError(ctx, err)
	}
	if job == nil {
		return ctx.NoContent(http.StatusNoContent)
	}
	data := struct {
		*service.Rebuild
		PlannedPauses []service.RebuildPaused `json:"planned_pauses,omitempty"`
	}{Rebuild: job}
	if job.Phase == service.RebuildPhaseReport {
		data.PlannedPauses, err = service.PlannedPauses(restic.NewRouter(), destinationNames)
		if err != nil {
			logger.Error("what closing the rebuild would pause cannot be told", zap.Error(err))
		}
	}

	return rebuildOK(ctx, "OK", data)
}

func rebuildRequestFrom(body codegen.RebuildRequest) service.RebuildRequest {
	request := service.RebuildRequest{Destination: body.Destination, BoxStamp: body.BoxStamp}
	if body.Mode != nil {
		request.Mode = string(*body.Mode)
	}
	for _, app := range body.Apps {
		request.Apps = append(request.Apps, service.RebuildApp{Name: app.Name, Stamp: app.Stamp, Data: app.Data != nil && *app.Data})
	}
	if body.AllowMissing != nil {
		request.AllowMissing = *body.AllowMissing
	}

	return request
}

func (a *AppManagement) StartRebuild(ctx echo.Context) error {
	var body codegen.RebuildRequest
	if err := ctx.Bind(&body); err != nil {
		return backupBadRequest(ctx, err)
	}
	// said before anything is read at the destination
	if job, err := service.LoadRebuild(); job != nil || err != nil {
		return backupBadRequest(ctx, service.ErrRebuildOpen)
	}
	request := rebuildRequestFrom(body)
	if err := service.ValidateRebuild(ctx.Request().Context(), restic.NewRouter(), request); err != nil {
		return backupBadRequest(ctx, err)
	}
	background := common.WithProperties(context.Background(), PropertiesFromQueryParams(ctx))
	if err := rebuilder().Start(background, request); err != nil {
		return backupBadRequest(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{Message: utils.Ptr("rebuilding this box")})
}

func (a *AppManagement) ResumeRebuild(ctx echo.Context) error {
	if job, err := service.LoadRebuild(); job == nil {
		return backupBadRequest(ctx, errors.Join(service.ErrNoRebuild, err))
	}
	if err := rebuilder().Resume(); err != nil {
		return backupBadRequest(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{Message: utils.Ptr("resumed")})
}

func (a *AppManagement) AbortRebuild(ctx echo.Context) error {
	if err := service.AbortRebuild(); err != nil {
		return backupBadRequest(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{Message: utils.Ptr("stopping after the step under way")})
}

func (a *AppManagement) CloseRebuild(ctx echo.Context) error {
	paused, err := service.CloseRebuild(restic.NewRouter(), destinationNames)
	if err != nil {
		return backupBadRequest(ctx, err)
	}

	return rebuildOK(ctx, "closed", paused)
}
