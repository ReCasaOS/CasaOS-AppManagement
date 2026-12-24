package v2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

// setStatus asks the owner's PUT /compose/web/status with body.
func setStatus(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := internalRequest(t, httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body)))
	request.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recorder := httptest.NewRecorder()
	assert.NilError(t, (&AppManagement{}).SetComposeAppStatus(echo.New().NewContext(request, recorder), "web"))

	return recorder
}

// recreate is a value of the status route: busy, it is the 409 that names what holds the app;
// a value the route does not know is still a 400.
func TestTheStatusRouteTakesRecreate(t *testing.T) {
	logger.LogInitConsoleOnly()
	previous, wasStacks := service.MyService, service.ListComposeStacks
	t.Cleanup(func() { service.MyService, service.ListComposeStacks = previous, wasStacks })
	composeFile := filepath.Join(t.TempDir(), "docker-compose.yml")
	assert.NilError(t, os.WriteFile(composeFile, []byte("name: web\nservices:\n  app:\n    image: app:latest\n"), 0o600))
	service.ListComposeStacks = func(context.Context) ([]api.Stack, error) {
		return []api.Stack{{ID: "web", ConfigFiles: composeFile}}, nil
	}
	service.MyService = planServices{compose: service.NewComposeService(), store: service.NewAppStoreManagement()}

	end, err := service.Begin("web", "update")
	assert.NilError(t, err)
	answer := setStatus(t, `"recreate"`)
	end()
	assert.Equal(t, answer.Code, http.StatusConflict, answer.Body.String())
	assert.Assert(t, strings.Contains(answer.Body.String(), "update in progress"), answer.Body.String())

	answer = setStatus(t, `"rebuild"`)
	assert.Equal(t, answer.Code, http.StatusBadRequest, answer.Body.String())

	// files that do not load leave the app out of the list: it is not found, and nothing is touched
	assert.NilError(t, os.WriteFile(composeFile, []byte("services:\n  app:\n    image: [\n"), 0o600))
	answer = setStatus(t, `"recreate"`)
	assert.Equal(t, answer.Code, http.StatusNotFound, answer.Body.String())
}
