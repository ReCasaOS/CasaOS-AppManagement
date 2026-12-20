package v2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

func TestTheLinkedAppsRoutes(t *testing.T) {
	was := service.BackupStopWithPath
	service.BackupStopWithPath = filepath.Join(t.TempDir(), "stop-with.json")
	t.Cleanup(func() { service.BackupStopWithPath = was })
	a := &AppManagement{}

	read := func(ctx echo.Context) map[string][]string {
		assert.NilError(t, a.BackupStopWith(ctx))
		recorder := ctx.Response().Writer.(*httptest.ResponseRecorder)
		assert.Equal(t, recorder.Code, http.StatusOK)
		var out codegen.BackupStopWithOK
		assert.NilError(t, json.Unmarshal(recorder.Body.Bytes(), &out))

		return out.Data.Links
	}
	save := func(body string) int {
		ctx := ownerCaller(t)
		ctx.SetRequest(httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body)))
		assert.NilError(t, a.SetBackupStopWith(ctx))

		return ctx.Response().Writer.(*httptest.ResponseRecorder).Code
	}

	assert.DeepEqual(t, read(ownerCaller(t)), map[string][]string{})
	for _, body := range []string{
		`{}`, `{"link":{}}`, `{"links":{},"extra":1}`, `not json`, `{"links":{}}{}`,
		`{"links":{"redis":["redis"]}}`, `{"links":{"redis":["casaos-system"]}}`,
	} {
		assert.Equal(t, save(body), http.StatusBadRequest, body)
	}
	assert.Equal(t, save(`{"links":{"redis":["freshrss","aiometadata"],"jarvis":[]}}`), http.StatusOK)
	assert.DeepEqual(t, read(ownerCaller(t)), map[string][]string{"redis": {"aiometadata", "freshrss"}})

	// a user account is told nothing of an app it does not see, on either side of a link
	user := visibilityCaller(t, "2")
	assert.NilError(t, service.AppVisibility.Hide("aiometadata", []int{2}))
	assert.DeepEqual(t, read(user), map[string][]string{"redis": {"freshrss"}})
	runs := runsFor(user, []service.BackupRunRecord{{App: "redis", AlsoStopped: []string{"aiometadata", "freshrss"}, NotStopped: []string{"aiometadata"}}})
	assert.DeepEqual(t, *runs[0].AlsoStopped, []string{"freshrss"})
	assert.Assert(t, runs[0].NotStopped == nil)

	assert.Equal(t, save(`{"links":{}}`), http.StatusOK)
	assert.DeepEqual(t, read(ownerCaller(t)), map[string][]string{})
}
