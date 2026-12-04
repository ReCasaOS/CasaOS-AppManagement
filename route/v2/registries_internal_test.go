package v2

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/docker"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

// fakeRegistries replaces the box's Docker config with a list kept here.
func fakeRegistries(t *testing.T, logins ...docker.Login) *[]string {
	t.Helper()
	list, save, del := registryLogins, saveRegistryLogin, deleteRegistryLogin
	t.Cleanup(func() { registryLogins, saveRegistryLogin, deleteRegistryLogin = list, save, del })
	var calls []string
	registryLogins = func() ([]docker.Login, error) { return logins, nil }
	saveRegistryLogin = func(_ context.Context, server, username, password string) (docker.Login, error) {
		calls = append(calls, "save "+server+" "+username+" "+password)
		if password == "wrong" {
			return docker.Login{}, docker.ErrLoginInvalid
		}
		return docker.Login{Server: server, Username: username}, nil
	}
	deleteRegistryLogin = func(server string) error {
		calls = append(calls, "delete "+server)
		if server == "gone.example.org" {
			return docker.ErrNoLogin
		}
		return nil
	}
	return &calls
}

func TestRegistryRoutesAreTheOwnersOnly(t *testing.T) {
	calls := fakeRegistries(t, docker.Login{Server: "ghcr.io", Username: "octocat"})
	a := &AppManagement{}
	routes := map[string]func(echo.Context) error{
		"list": a.GetRegistries,
		"save": a.SetRegistry,
		"delete": func(c echo.Context) error {
			return a.DeleteRegistry(c, codegen.DeleteRegistryParams{Server: "ghcr.io"})
		},
	}
	for name, route := range routes {
		ctx := visibilityCaller(t, "2")
		assert.NilError(t, route(ctx), name)
		assert.Equal(t, ctx.Response().Status, http.StatusForbidden, name)
	}
	assert.Equal(t, len(*calls), 0)
}

func TestTheOwnerListsSavesAndForgetsARegistryLogin(t *testing.T) {
	calls := fakeRegistries(t, docker.Login{Server: "ghcr.io", Username: "octocat"})
	a := &AppManagement{}

	ctx, rec := ownerCall(t, http.MethodGet, "/", "")
	assert.NilError(t, a.GetRegistries(ctx))
	assert.Equal(t, rec.Code, http.StatusOK)
	assert.Assert(t, strings.Contains(rec.Body.String(), `"data":[{"server":"ghcr.io","username":"octocat"}]`), rec.Body.String())

	ctx, rec = ownerCall(t, http.MethodPut, "/", `{"server":"registry.example.org:5000","username":"ci","password":"s3cret"}`)
	assert.NilError(t, a.SetRegistry(ctx))
	assert.Equal(t, rec.Code, http.StatusOK)
	// the answer names the registry and the user, never the password
	assert.Assert(t, strings.Contains(rec.Body.String(), `"server":"registry.example.org:5000"`), rec.Body.String())
	assert.Assert(t, !strings.Contains(rec.Body.String(), "s3cret"), rec.Body.String())

	// a login the registry refuses is a bad request
	ctx, rec = ownerCall(t, http.MethodPut, "/", `{"server":"ghcr.io","username":"ci","password":"wrong"}`)
	assert.NilError(t, a.SetRegistry(ctx))
	assert.Equal(t, rec.Code, http.StatusBadRequest)
	// and so is a body that is not one, which is not quoted back
	ctx, rec = ownerCall(t, http.MethodPut, "/", `{"password":"s3cret"`)
	assert.NilError(t, a.SetRegistry(ctx))
	assert.Equal(t, rec.Code, http.StatusBadRequest)
	assert.Assert(t, !strings.Contains(rec.Body.String(), "s3cret"), rec.Body.String())

	ctx, rec = ownerCall(t, http.MethodDelete, "/", "")
	assert.NilError(t, a.DeleteRegistry(ctx, codegen.DeleteRegistryParams{Server: docker.HubServer}))
	assert.Equal(t, rec.Code, http.StatusOK)
	ctx, rec = ownerCall(t, http.MethodDelete, "/", "")
	assert.NilError(t, a.DeleteRegistry(ctx, codegen.DeleteRegistryParams{Server: "gone.example.org"}))
	assert.Equal(t, rec.Code, http.StatusNotFound)

	assert.DeepEqual(t, *calls, []string{
		"save registry.example.org:5000 ci s3cret", "save ghcr.io ci wrong",
		"delete " + docker.HubServer, "delete gone.example.org",
	})
}

func TestAFailureThatIsNotARefusalKeepsItsTextInTheLog(t *testing.T) {
	fakeRegistries(t)
	registryLogins = func() ([]docker.Login, error) {
		return nil, errors.New("open /root/.docker/config.json: permission denied")
	}
	ctx, rec := ownerCall(t, http.MethodGet, "/", "")
	assert.NilError(t, (&AppManagement{}).GetRegistries(ctx))
	assert.Equal(t, rec.Code, http.StatusInternalServerError)
	assert.Assert(t, !strings.Contains(rec.Body.String(), "/root"), rec.Body.String())
}
