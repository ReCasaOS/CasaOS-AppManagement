package v2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

func getGPU(t *testing.T, owner bool, params codegen.GetGPUParams) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	if owner {
		request = internalRequest(t, request)
	} else {
		request.RemoteAddr = "203.0.113.5:40000"
		request.Header.Set("user_id", "2")
	}
	recorder := httptest.NewRecorder()
	assert.NilError(t, (&AppManagement{}).GetGPU(echo.New().NewContext(request, recorder), params))

	return recorder
}

func TestGetGPUForbiddenForUser(t *testing.T) {
	assert.Equal(t, getGPU(t, false, codegen.GetGPUParams{}).Code, http.StatusForbidden)
}

func TestGetGPUHostOnly(t *testing.T) {
	answer := getGPU(t, true, codegen.GetGPUParams{})
	assert.Equal(t, answer.Code, http.StatusOK)

	var body map[string]map[string]json.RawMessage
	assert.NilError(t, json.Unmarshal(answer.Body.Bytes(), &body))
	assert.Assert(t, body["data"]["cards"] != nil && body["data"]["usable"] != nil, answer.Body.String())
	_, has := body["data"]["services"]
	assert.Assert(t, !has, "no services without ?app=: %s", answer.Body.String())
}
