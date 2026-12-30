package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/docker/api/types/container"
	"gotest.tools/v3/assert"
)

// appsInDocker puts each app on disk and gives docker a daemon that lists one container
// for each, which is all a check of every app needs before it asks the registries.
func appsInDocker(t *testing.T, services map[string]string) {
	t.Helper()
	appsInDockerFrom(t, services, nil)
}

// appsInDockerFrom is appsInDocker with, by app, the image its container was created from.
func appsInDockerFrom(t *testing.T, services, images map[string]string) {
	t.Helper()

	containers := []container.Summary{}
	for name, service := range services {
		file := filepath.Join(t.TempDir(), common.ComposeYAMLFileName)
		assert.NilError(t, os.WriteFile(file, []byte("name: "+name+"\nservices:\n  app:\n    "+service+"\n"), 0o600))
		containers = append(containers, container.Summary{ID: name, Image: images[name], State: "running", Labels: map[string]string{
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
}

// CasaOS#297: a badge set before an app moved to an image the check cannot ask about stayed
// for good. The cache file is what such a box holds, and the next check has to clear it.
func TestACheckClearsABadgeItCanNoLongerAnswerFor(t *testing.T) {
	updateChecksOffFiles(t)
	MyService = &store{appStoreManagement: NewAppStoreManagement(), compose: NewComposeService()}

	// nothing listens on port 1: those registries fail at once, without the network
	appsInDocker(t, map[string]string{
		"built":       "image: local/home-assistant:2026.12.0-pyelftools033\n    build: .",
		"own":         "image: localhost:1/home-assistant:own",
		"unreachable": "image: localhost:1/acme/app:1.0",
	})
	assert.NilError(t, os.WriteFile(imageUpdateStatePath, []byte(
		`{"registry":{"built":true,"own":false,"unreachable":true},"offered":{"built":true,"own":true,"unreachable":true}}`), 0o600))
	LoadImageUpdates()

	result, err := CheckImageUpdates(context.Background())
	assert.NilError(t, err)
	assert.Equal(t, len(result.Unchecked), 2, "%v", result.Unchecked)
	assert.Equal(t, len(result.Updatable), 0, "%v", result.Updatable)

	// as the next start reads it
	imageUpdates.Lock()
	imageUpdates.registry, imageUpdates.offered = map[string]bool{}, map[string]bool{}
	imageUpdates.Unlock()
	LoadImageUpdates()

	// built on this box: nobody looks, so no answer at all, and nothing for the buttons either
	assert.Assert(t, ImageUpdateAvailable("built") == nil)
	assert.Assert(t, !imageUpdatable("built"))
	// the button, asked again, offers nothing
	assert.Assert(t, ImageUpdateAvailable("own") != nil && !*ImageUpdateAvailable("own"))
	// an unreachable registry is not evidence that the moved image is gone
	assert.Assert(t, ImageUpdateAvailable("unreachable") != nil && *ImageUpdateAvailable("unreachable"))
}
