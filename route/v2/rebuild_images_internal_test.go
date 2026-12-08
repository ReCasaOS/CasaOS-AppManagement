package v2

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

// A rebuild that cannot start says why as a bad request the card shows, a busy app as a
// conflict; only what nobody expected is a server error.
func TestARebuildRefusedIsABadRequest(t *testing.T) {
	answer := func(err error) int {
		recorder := httptest.NewRecorder()
		ctx := echo.New().NewContext(httptest.NewRequest(http.MethodPost, "/", nil), recorder)
		assert.NilError(t, rebuildRefused(ctx, err))

		return recorder.Code
	}

	assert.Equal(t, answer(service.ErrRebuildNothingBuilt), http.StatusBadRequest)
	assert.Equal(t, answer(service.ErrRebuildGitApp), http.StatusBadRequest)
	assert.Equal(t, answer(service.ErrRebuildPinnedImage), http.StatusBadRequest)
	assert.Equal(t, answer(service.ErrRebuildNoSources{Service: "hermes", Context: "/var/lib/casaos/apps/jarvis"}), http.StatusBadRequest)
	assert.Equal(t, answer(service.ErrAppBusy{App: "jarvis", Running: "update"}), http.StatusConflict)
	assert.Equal(t, answer(errors.New("the daemon is gone")), http.StatusInternalServerError)
}

// The card offers the rebuild from the grid alone: it does not read every app's compose file.
func TestTheGridSaysAnAppIsBuiltHere(t *testing.T) {
	item := func(services types.Services) *codegen.WebAppGridItem {
		got, err := WebAppGridItemAdapterV2(&codegen.ComposeAppWithStoreInfo{
			Compose: &codegen.ComposeApp{Name: "jarvis", Services: services},
		})
		assert.NilError(t, err)

		return got
	}

	built := item(types.Services{"hermes": {Name: "hermes", Build: &types.BuildConfig{Context: "."}}})
	assert.Assert(t, built.Built != nil && *built.Built)

	pulled := item(types.Services{"searxng": {Name: "searxng", Image: "searxng/searxng:latest"}})
	assert.Assert(t, pulled.Built == nil, "absent, not false: the grid stays as it was for every other app")
}
