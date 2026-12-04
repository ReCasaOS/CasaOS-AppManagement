package v2

import (
	"errors"
	"net/http"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/docker"
	"github.com/ReCasaOS/CasaOS-Common/utils"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// replaceable in tests
var (
	registryLogins      = docker.Logins
	saveRegistryLogin   = docker.SaveLogin
	deleteRegistryLogin = docker.DeleteLogin
)

// registryError answers what err is. The texts of the package are written to be shown; any
// other error may name a file, so its text goes to the log and not to the answer.
func registryError(ctx echo.Context, err error) error {
	message := err.Error()
	switch {
	case errors.Is(err, docker.ErrLoginInvalid), errors.Is(err, docker.ErrLoginHelper):
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	case errors.Is(err, docker.ErrNoLogin):
		return ctx.JSON(http.StatusNotFound, codegen.ResponseNotFound{Message: &message})
	}
	logger.Error("the registry logins could not be read or written", zap.Error(err))
	message = "the registry logins could not be read or written"
	return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
}

func registryOf(login docker.Login) codegen.Registry {
	return codegen.Registry{Server: login.Server, Username: login.Username}
}

// GetRegistries lists the registries the box has a login for (owner only). No password leaves.
func (a *AppManagement) GetRegistries(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	logins, err := registryLogins()
	if err != nil {
		return registryError(ctx, err)
	}
	data := make([]codegen.Registry, 0, len(logins))
	for _, login := range logins {
		data = append(data, registryOf(login))
	}
	return ctx.JSON(http.StatusOK, codegen.RegistriesOK{Message: utils.Ptr("OK"), Data: &data})
}

// SetRegistry signs in to a registry and keeps the login (owner only). The body holds a
// password: nothing of it is logged, and what a bad body is said to be does not quote it.
func (a *AppManagement) SetRegistry(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	var body codegen.RegistryLogin
	if err := ctx.Bind(&body); err != nil {
		message := "the body is not a registry login"
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}
	login, err := saveRegistryLogin(ctx.Request().Context(), body.Server, body.Username, body.Password)
	if err != nil {
		return registryError(ctx, err)
	}
	data := registryOf(login)
	return ctx.JSON(http.StatusOK, codegen.RegistryOK{Message: utils.Ptr("OK"), Data: &data})
}

// DeleteRegistry forgets the login of a registry (owner only).
func (a *AppManagement) DeleteRegistry(ctx echo.Context, params codegen.DeleteRegistryParams) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	if err := deleteRegistryLogin(params.Server); err != nil {
		return registryError(ctx, err)
	}
	return ctx.JSON(http.StatusOK, codegen.ResponseOK{Message: utils.Ptr("OK")})
}
