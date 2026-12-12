package v2

import (
	"context"
	"errors"
	"net/http"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/ReCasaOS/CasaOS-Common/utils"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// The cleanup is the owner's: it lists the images and the volumes of every app, hidden
// ones included, and it deletes.

func (a *AppManagement) DockerCleanup(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	report, err := service.DockerCleanup(ctx.Request().Context())
	if err != nil {
		message := err.Error()
		logger.Error("failed to measure what a cleanup would free", zap.Error(err))
		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}

	return ctx.JSON(http.StatusOK, codegen.DockerCleanupOK{Data: report})
}

func (a *AppManagement) PruneBuildCache(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	freed, err := service.PruneBuildCache(ctx.Request().Context())
	if held, refused := cleanupRefused(ctx, err); refused {
		return held
	}
	if err != nil {
		message := err.Error()
		logger.Error("failed to prune the build cache", zap.Error(err))
		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}
	logger.Info("pruned the build cache", zap.Int64("bytes", freed))
	service.RecordManualCleanup(service.CleanupRunBuildCache, 0, freed)

	return ctx.JSON(http.StatusOK, codegen.CleanupResultOK{
		Data: &codegen.CleanupResult{Removed: []string{}, Refused: map[string]string{}, Size: freed},
	})
}

func (a *AppManagement) RemoveLeftoverImages(ctx echo.Context) error {
	return removeLeftovers(ctx, service.CleanupRunImages, service.RemoveLeftoverImages)
}

// KeepImage and StopKeepingImage are the owner's mark on an image: a kept image is left out
// of the report and out of every deletion.
func (a *AppManagement) KeepImage(ctx echo.Context, params codegen.KeepImageParams) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	err := service.KeepImage(ctx.Request().Context(), params.Id)
	if errors.Is(err, service.ErrNoSuchImage) {
		message := err.Error()
		return ctx.JSON(http.StatusNotFound, codegen.ResponseNotFound{Message: &message})
	}
	if err != nil {
		message := err.Error()
		logger.Error("failed to keep an image out of the cleanup", zap.String("image", params.Id), zap.Error(err))
		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}
	logger.Info("an image is kept out of the cleanup", zap.String("image", params.Id))

	return ctx.JSON(http.StatusOK, codegen.ResponseOK{Message: utils.Ptr("OK")})
}

func (a *AppManagement) StopKeepingImage(ctx echo.Context, params codegen.StopKeepingImageParams) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	if err := service.StopKeepingImage(params.Id); err != nil {
		message := err.Error()
		logger.Error("failed to stop keeping an image out of the cleanup", zap.String("image", params.Id), zap.Error(err))
		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}
	logger.Info("an image is no longer kept out of the cleanup", zap.String("image", params.Id))

	return ctx.JSON(http.StatusOK, codegen.ResponseOK{Message: utils.Ptr("OK")})
}

func (a *AppManagement) RemoveLeftoverVolumes(ctx echo.Context) error {
	return removeLeftovers(ctx, service.CleanupRunVolumes, service.RemoveLeftoverVolumes)
}

// CleanupSchedule is the weekly switch and the last runs.
func (a *AppManagement) CleanupSchedule(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	schedule, err := service.CleanupSchedule(service.BoxNow())
	if err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}

	return ctx.JSON(http.StatusOK, codegen.CleanupScheduleOK{Data: schedule})
}

func (a *AppManagement) SetCleanupSchedule(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	// a pointer: a body that leaves `weekly` out must not read as "turn it off"
	var body struct {
		Weekly *bool `json:"weekly"`
	}
	if err := ctx.Bind(&body); err != nil || body.Weekly == nil {
		message := "weekly: true or false is required"
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}
	schedule, err := service.SetCleanupWeekly(*body.Weekly, service.BoxNow())
	if err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}
	logger.Info("weekly cleanup switched", zap.Bool("on", *body.Weekly))

	return ctx.JSON(http.StatusOK, codegen.CleanupScheduleOK{Data: schedule})
}

func (a *AppManagement) RemoveOrphanFolders(ctx echo.Context) error {
	return removeLeftovers(ctx, "folders", service.RemoveOrphanFolders)
}

// removeLeftovers is the two deletions: the owner's, a list that only narrows what the
// report offers, a refusal while what the apps claim cannot be told.
func removeLeftovers(ctx echo.Context, what string, remove func(context.Context, []string) (*codegen.CleanupResult, error)) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	var selection codegen.RemoveLeftoverImagesJSONRequestBody
	if err := ctx.Bind(&selection); err != nil || len(selection.Names) == 0 {
		message := "names: the list of what to delete is required"
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	result, err := remove(ctx.Request().Context(), selection.Names)
	if held, refused := cleanupRefused(ctx, err); refused {
		return held
	}
	if err != nil {
		message := err.Error()
		logger.Error("failed to delete leftovers", zap.String("what", what), zap.Error(err))
		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}
	logger.Info("deleted leftovers", zap.String("what", what), zap.Strings("removed", result.Removed), zap.Int64("bytes", result.Size))
	if what != "folders" {
		service.RecordManualCleanup(what, len(result.Removed), result.Size)
	}

	return ctx.JSON(http.StatusOK, codegen.CleanupResultOK{Data: result})
}

// cleanupRefused answers 409 for a cleanup that is held, with why; refused is false for
// any other error, and for none.
func cleanupRefused(ctx echo.Context, err error) (answer error, refused bool) {
	var held service.ErrCleanupHeld
	if !errors.As(err, &held) {
		return nil, false
	}
	message := held.Error()

	return ctx.JSON(http.StatusConflict, codegen.ResponseConflict{Message: &message}), true
}
