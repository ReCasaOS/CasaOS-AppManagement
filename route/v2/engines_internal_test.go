package v2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

func getEngines(t *testing.T, owner bool) *httptest.ResponseRecorder {
	t.Helper()
	old := listEngines
	t.Cleanup(func() { listEngines = old })
	listEngines = func(context.Context) []engine.Status {
		return []engine.Status{
			{Kind: engine.KindDocker, Default: true},
			{Kind: engine.KindPodman, Running: true, Version: "5.4.2", APIVersion: "1.41", Lacks: []string{engine.LacksGPU}},
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	if owner {
		request = internalRequest(t, request)
	} else {
		request.RemoteAddr = "203.0.113.5:40000"
		request.Header.Set("user_id", "2")
	}
	recorder := httptest.NewRecorder()
	assert.NilError(t, (&AppManagement{}).GetEngines(echo.New().NewContext(request, recorder)))
	return recorder
}

func TestGetEnginesForbiddenForUser(t *testing.T) {
	assert.Equal(t, getEngines(t, false).Code, http.StatusForbidden)
}

func TestGetEnginesForOwner(t *testing.T) {
	answer := getEngines(t, true)
	assert.Equal(t, answer.Code, http.StatusOK)
	assert.Equal(t, answer.Body.String(), `{"data":[`+
		`{"api_version":"","default":true,"kind":"docker","lacks":[],"running":false,"version":""},`+
		`{"api_version":"1.41","default":false,"kind":"podman","lacks":["gpu"],"running":true,"version":"5.4.2"}]}`+"\n")
}
