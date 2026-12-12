package v2

import (
	"context"
	"net/http"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/docker"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	v1 "github.com/ReCasaOS/CasaOS-AppManagement/service/v1"
	"github.com/ReCasaOS/CasaOS-Common/utils"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

func (a *AppManagement) PullImages(ctx echo.Context, params codegen.PullImagesParams) error {
	// attach context key/value pairs from upstream
	backgroundCtx := context.Background()

	if params.ContainerIds != nil {
		containerIDs := strings.Split(*params.ContainerIds, ",")
		for _, containerID := range containerIDs {

			container, err := docker.Container(backgroundCtx, containerID)
			if err != nil {
				logger.Error("get container info failed", zap.Error(err))
				continue
			}

			imageName := docker.ImageName(container)
			if imageName == "" {
				continue
			}

			// listed as running while it pulls: see MarkInProgress
			done := service.MarkInProgress(v1.AppName(container), "update")
			go func(containerID, imageName string) {
				defer done()
				backgroundCtx := common.WithProperties(backgroundCtx, PropertiesFromQueryParams(ctx))

				common.SetProperties(backgroundCtx, map[string]string{
					common.PropertyTypeAppName.Name: v1.AppName(container),
					common.PropertyTypeAppIcon.Name: v1.AppIcon(container),
				})

				_, err := service.MyService.Docker().PullLatestImage(backgroundCtx, imageName)
				if err != nil {
					logger.Error("pull new image failed", zap.Error(err), zap.String("image", imageName))
				}
			}(containerID, imageName)
		}
	}

	return ctx.JSON(http.StatusOK, codegen.PullImagesOK{
		Message: utils.Ptr("Images are being pulled asynchronously"),
	})
}
