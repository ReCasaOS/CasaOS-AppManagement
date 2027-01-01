package v2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	dockercontainer "github.com/docker/docker/api/types/container"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

// The update button on an app whose registry does not answer: what is known without it, that
// the container runs a later version than the file names, is told beside the failure.
func TestTheUpdateButtonSaysWhyAlsoWhenTheRegistryFails(t *testing.T) {
	logger.LogInitConsoleOnly()
	previous := service.MyService
	t.Cleanup(func() { service.MyService = previous })
	service.MyService = planServices{compose: service.NewComposeService(), store: service.NewAppStoreManagement()}

	containers := []dockercontainer.Summary{}
	for name, running := range map[string]string{"ahead": "localhost:1/acme/app:2.0", "level": "localhost:1/acme/app:1.0"} {
		file := filepath.Join(t.TempDir(), common.ComposeYAMLFileName)
		// nothing listens on port 1: the registry fails at once, without the network
		assert.NilError(t, os.WriteFile(file, []byte("name: "+name+"\nservices:\n  app:\n    image: localhost:1/acme/app:1.0\n"), 0o600))
		containers = append(containers, dockercontainer.Summary{ID: name, Image: running, State: "running", Labels: map[string]string{
			api.ProjectLabel: name, api.ServiceLabel: "app", api.ConfigFilesLabel: file,
		}})
	}
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.51")
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			_ = json.NewEncoder(w).Encode(containers)
		}
	}))
	t.Cleanup(daemon.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+daemon.Listener.Addr().String())

	press := func(app string) string {
		answer := callAs(t, true, http.MethodPatch, "", func(c echo.Context) error {
			return (&AppManagement{}).UpdateComposeApp(c, app, codegen.UpdateComposeAppParams{})
		})
		assert.Equal(t, answer.Code, http.StatusOK, answer.Body.String())
		var ok codegen.ComposeAppUpdateOK
		assert.NilError(t, json.Unmarshal(answer.Body.Bytes(), &ok))

		return *ok.Message
	}

	ahead := press("ahead")
	assert.Assert(t, strings.Contains(ahead, "`ahead` is not updated: service app: the update would install localhost:1/acme/app:1.0, behind the localhost:1/acme/app:2.0 its container runs"), ahead)
	assert.Assert(t, strings.Contains(ahead, "could not"), ahead)

	level := press("level")
	assert.Assert(t, strings.HasPrefix(level, "could not check compose app `level`: "), level)
}
