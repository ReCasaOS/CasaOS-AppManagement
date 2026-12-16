package v2

import (
	"net/http"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/hostdev"
	"github.com/labstack/echo/v4"
)

// listHostDevices is a seam so tests read a fake tree.
var listHostDevices = hostdev.Default.List

// GetHostDevices lists the host's devices an app can be given one by one (owner only).
func (a *AppManagement) GetHostDevices(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	data := []codegen.HostDevice{}
	for _, d := range listHostDevices() {
		h := codegen.HostDevice{Path: d.Path, Kind: codegen.HostDeviceKind(d.Kind), Driver: d.Driver, Gid: d.GID}
		if d.Group != "" {
			h.Group = &d.Group
		}
		if d.Name != "" {
			h.Name = &d.Name
		}
		data = append(data, h)
	}
	return ctx.JSON(http.StatusOK, codegen.HostDevicesOK{Data: &data})
}
