package v2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

// callAs runs route on a request of the owner, or of the account 2 from outside.
func callAs(t *testing.T, owner bool, method, body string, route func(echo.Context) error) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, "/", strings.NewReader(body))
	if owner {
		request = internalRequest(t, request)
	} else {
		request.RemoteAddr = "203.0.113.5:40000"
		request.Header.Set("user_id", "2")
	}
	recorder := httptest.NewRecorder()
	assert.NilError(t, route(echo.New().NewContext(request, recorder)))

	return recorder
}

func TestOnlyTheOwnerSeesOrUsesTheCopy(t *testing.T) {
	wasList, wasRoot, wasSums := service.UpdateWithoutCopyPath, service.BeforeUpdateRoot, service.BeforeUpdateSumRoot
	t.Cleanup(func() {
		service.UpdateWithoutCopyPath, service.BeforeUpdateRoot, service.BeforeUpdateSumRoot = wasList, wasRoot, wasSums
	})
	service.BeforeUpdateSumRoot = filepath.Join(t.TempDir(), "sums")
	service.UpdateWithoutCopyPath = filepath.Join(t.TempDir(), "update-without-copy.json")
	root := t.TempDir()
	service.BeforeUpdateRoot = filepath.Join(root, "before-update")
	assert.NilError(t, os.MkdirAll(filepath.Join(service.BeforeUpdateRoot, "web"), 0o700))
	t.Setenv("DOCKER_HOST", "unix:///nonexistent/docker.sock")

	a := &AppManagement{}
	routes := func(app string) map[string]func(echo.Context) error {
		return map[string]func(echo.Context) error{
			"GET copy":         func(c echo.Context) error { return a.GetBeforeUpdate(c, app, codegen.GetBeforeUpdateParams{}) },
			"POST restore":     func(c echo.Context) error { return a.RestoreBeforeUpdate(c, app) },
			"DELETE copy":      func(c echo.Context) error { return a.DeleteBeforeUpdate(c, app) },
			"GET without copy": func(c echo.Context) error { return a.GetUpdateWithoutCopy(c, app) },
			"PUT without copy": func(c echo.Context) error { return a.SetUpdateWithoutCopy(c, app) },
		}
	}
	for name, route := range routes("web") {
		assert.Equal(t, callAs(t, false, http.MethodPut, `{"on":true}`, route).Code, http.StatusForbidden, name)
	}
	assert.Assert(t, !service.UpdateWithoutCopy.Has("web"))

	// a name that is no app's never reaches the copies' root
	for name, route := range routes("..") {
		if name == "GET without copy" {
			continue
		}
		assert.Equal(t, callAs(t, true, http.MethodPut, `{"on":true}`, route).Code, http.StatusBadRequest, name)
	}
	_, err := os.Stat(filepath.Join(service.BeforeUpdateRoot, "web"))
	assert.NilError(t, err)

	set := routes("web")["PUT without copy"]
	assert.Equal(t, callAs(t, true, http.MethodPut, `{}`, set).Code, http.StatusBadRequest)
	answer := callAs(t, true, http.MethodPut, `{"on":true}`, set)
	assert.Equal(t, answer.Code, http.StatusOK)
	assert.Assert(t, strings.Contains(answer.Body.String(), `"on":true`), answer.Body.String())
	assert.Assert(t, service.UpdateWithoutCopy.Has("web"))

	assert.Equal(t, callAs(t, true, http.MethodDelete, "", routes("web")["DELETE copy"]).Code, http.StatusOK)
	_, err = os.Stat(filepath.Join(service.BeforeUpdateRoot, "web"))
	assert.Assert(t, os.IsNotExist(err), "the copy is still there")
}

// planServices is what the plan of an update of every app reaches.
type planServices struct {
	service.Services
	compose *service.ComposeService
	store   *service.AppStoreManagement
}

func (s planServices) Compose() *service.ComposeService                { return s.compose }
func (s planServices) AppStoreManagement() *service.AppStoreManagement { return s.store }

// Measuring the copies walks every app's data: only the owner's plan does.
func TestANonOwnersPlanIsNotMeasured(t *testing.T) {
	previous, wasStacks, wasPlan := service.MyService, service.ListComposeStacks, planUpdateAll
	t.Cleanup(func() { service.MyService, service.ListComposeStacks, planUpdateAll = previous, wasStacks, wasPlan })
	service.MyService = planServices{compose: service.NewComposeService(), store: service.NewAppStoreManagement()}
	service.ListComposeStacks = func(context.Context) ([]api.Stack, error) { return nil, nil }
	measured := []bool{}
	planUpdateAll = func(_ context.Context, _ map[string]*service.ComposeApp, _ func(*service.ComposeApp) bool, _ func(string) (*service.ComposeApp, error), measure bool) []codegen.ComposeAppUpdatePlanApp {
		measured = append(measured, measure)
		return nil
	}

	plan := func(c echo.Context) error {
		return (&AppManagement{}).ComposeAppUpdatePlan(c, codegen.ComposeAppUpdatePlanParams{})
	}
	assert.Equal(t, callAs(t, false, http.MethodGet, "", plan).Code, http.StatusOK)
	assert.Equal(t, callAs(t, true, http.MethodGet, "", plan).Code, http.StatusOK)
	assert.DeepEqual(t, measured, []bool{false, true})
}

// The go-back answers at once: 404 with no copy, 409 for a copy changed since it was taken or
// while another operation holds the app.
func TestARestoreAnswersNoCopyAndBusy(t *testing.T) {
	wasRoot, previous, wasStacks, wasSums := service.BeforeUpdateRoot, service.MyService, service.ListComposeStacks, service.BeforeUpdateSumRoot
	t.Cleanup(func() {
		service.BeforeUpdateRoot, service.MyService, service.ListComposeStacks, service.BeforeUpdateSumRoot = wasRoot, previous, wasStacks, wasSums
	})
	service.BeforeUpdateRoot = filepath.Join(t.TempDir(), "before-update")
	service.BeforeUpdateSumRoot = filepath.Join(t.TempDir(), "sums")
	composeFile := filepath.Join(t.TempDir(), "docker-compose.yml")
	assert.NilError(t, os.WriteFile(composeFile, []byte("name: web\nservices:\n  app:\n    image: app:latest\n"), 0o600))
	service.ListComposeStacks = func(context.Context) ([]api.Stack, error) {
		return []api.Stack{{ID: "web", ConfigFiles: composeFile}}, nil
	}
	service.MyService = planServices{compose: service.NewComposeService(), store: service.NewAppStoreManagement()}

	restore := func(c echo.Context) error { return (&AppManagement{}).RestoreBeforeUpdate(c, "web") }
	assert.Equal(t, callAs(t, true, http.MethodPost, "", restore).Code, http.StatusNotFound)

	// the room is a walk of the app's data: measured only when asked
	get := func(c echo.Context) error {
		return (&AppManagement{}).GetBeforeUpdate(c, "web", codegen.GetBeforeUpdateParams{})
	}
	answer := callAs(t, true, http.MethodGet, "", get)
	assert.Equal(t, answer.Code, http.StatusOK)
	assert.Assert(t, !strings.Contains(answer.Body.String(), `"room"`), answer.Body.String())

	// a copy its checksums do not vouch for is refused as changed: 409, not a failure of the box
	copyDir := filepath.Join(service.BeforeUpdateRoot, "web")
	assert.NilError(t, os.MkdirAll(copyDir, 0o700))
	assert.NilError(t, os.WriteFile(filepath.Join(copyDir, "manifest.json"), []byte(`{"app":"web","complete":true}`), 0o600))
	answer = callAs(t, true, http.MethodPost, "", restore)
	assert.Equal(t, answer.Code, http.StatusConflict, answer.Body.String())
	assert.NilError(t, os.RemoveAll(copyDir))

	end, err := service.Begin("web", "backup")
	assert.NilError(t, err)
	defer end()
	assert.Equal(t, callAs(t, true, http.MethodPost, "", restore).Code, http.StatusConflict)
}

// Going on without a copy of the app's data is the owner's call.
func TestWithoutCopyIsOwnerOnly(t *testing.T) {
	without := true
	update := func(c echo.Context) error {
		return (&AppManagement{}).UpdateComposeApp(c, "immich", codegen.UpdateComposeAppParams{WithoutCopy: &without})
	}
	assert.Equal(t, callAs(t, false, http.MethodPatch, "", update).Code, http.StatusForbidden)
}

// "Without a copy" is the owner's to say, in the update of every app as in the update of one.
func TestOnlyTheOwnerUpdatesEveryAppWithoutACopy(t *testing.T) {
	previous, wasStacks := service.MyService, service.ListComposeStacks
	t.Cleanup(func() { service.MyService, service.ListComposeStacks = previous, wasStacks })
	service.MyService = planServices{compose: service.NewComposeService(), store: service.NewAppStoreManagement()}
	service.ListComposeStacks = func(context.Context) ([]api.Stack, error) { return nil, nil }
	// a run started by the route reads MyService: it ends before the test puts it back
	t.Cleanup(func() {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if run := service.CurrentUpdateAllRun(); run == nil || run.FinishedAt != nil {
				return
			}
		}
	})

	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"ids":["web"],"without_copy":["web"]}`))
	request.Header.Set("Content-Type", "application/json")
	request.RemoteAddr = "203.0.113.5:40000"
	request.Header.Set("user_id", "2")
	recorder := httptest.NewRecorder()
	assert.NilError(t, (&AppManagement{}).UpdateComposeApps(echo.New().NewContext(request, recorder)))

	assert.Equal(t, recorder.Code, http.StatusForbidden, recorder.Body.String())
}

func TestOnlyTheOwnerChecksAnUpdate(t *testing.T) {
	a := &AppManagement{}
	for name, route := range map[string]func(string) func(echo.Context) error{
		"GET": func(app string) func(echo.Context) error {
			return func(c echo.Context) error { return a.GetUpdateCheck(c, app) }
		},
		"POST": func(app string) func(echo.Context) error {
			return func(c echo.Context) error { return a.StartUpdateCheck(c, app) }
		},
	} {
		assert.Equal(t, callAs(t, false, name, "", route("web")).Code, http.StatusForbidden, name)
		assert.Equal(t, callAs(t, true, name, "", route("..")).Code, http.StatusBadRequest, name)
	}
	answer := callAs(t, true, http.MethodGet, "", func(c echo.Context) error { return a.GetUpdateCheck(c, "web") })
	assert.Equal(t, answer.Code, http.StatusOK)
	assert.Assert(t, strings.Contains(answer.Body.String(), `"state":"none"`), answer.Body.String())
}
