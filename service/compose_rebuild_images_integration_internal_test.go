package service

import (
	"context"
	"fmt"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"os"
	"path/filepath"
	"testing"
	"time"

	appdocker "github.com/ReCasaOS/CasaOS-AppManagement/pkg/docker"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"
	"gotest.tools/v3/assert"
)

// A rebuild against the daemon: a first build, new sources, a Dockerfile that does not
// build, then an image whose container exits at once.
func TestARebuildAgainstTheDaemon(t *testing.T) {
	if os.Getenv("CASAOS_INTEGRATION") == "" {
		t.Skip("set CASAOS_INTEGRATION=1 to run against a Docker daemon")
	}
	if !appdocker.IsDaemonRunning() {
		t.Skip("Docker daemon is not running")
	}
	logger.LogInitConsoleOnly()

	ctx := context.Background()
	name := fmt.Sprintf("casaos-rebuild-%d", time.Now().UnixNano())
	dir := t.TempDir()
	write := func(file, content string) {
		t.Helper()
		assert.NilError(t, os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644))
	}
	const runs = "FROM busybox:1.36\nCOPY version /version\nCMD [\"sh\", \"-c\", \"cat /version; exec sleep 3600\"]\n"
	write("Dockerfile", runs)
	write("version", "v1\n")
	write("docker-compose.yml", "services:\n  web:\n    build: .\n")

	backend, dockerClient, err := apiService(engine.Docker)
	assert.NilError(t, err)
	t.Cleanup(func() { _ = dockerClient.Close() })
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = backend.Down(cleanup, name, api.DownOptions{RemoveOrphans: true, Images: "all"})
	})

	rebuild := func() error {
		t.Helper()
		app, err := LoadComposeAppFromConfigFile(name, filepath.Join(dir, "docker-compose.yml"))
		assert.NilError(t, err)
		assert.NilError(t, app.RebuildImagesRefusal())

		return app.rebuildImages(ctx, composeRebuildRuntime{}, backend, os.Stderr)
	}
	// the image the app's one running container was created from
	runningImage := func() string {
		t.Helper()
		containers, err := dockerClient.ContainerList(ctx, client.ContainerListOptions{
			Filters: make(client.Filters).Add("label", api.ProjectLabel+"="+name),
		})
		assert.NilError(t, err)
		assert.Equal(t, len(containers.Items), 1, "one running container")

		return containers.Items[0].ImageID
	}

	assert.NilError(t, rebuild())
	first := runningImage()

	write("version", "v2\n")
	assert.NilError(t, rebuild())
	second := runningImage()
	assert.Assert(t, second != first, "new sources must give the container a new image")

	write("Dockerfile", "FROM busybox:1.36\nRUN false\n")
	assert.Assert(t, rebuild() != nil, "a Dockerfile that does not build is an error")
	assert.Equal(t, runningImage(), second, "a failed build leaves the app as it runs")

	write("Dockerfile", "FROM busybox:1.36\nCMD [\"false\"]\n")
	assert.Assert(t, rebuild() != nil, "a container that exits at once is an error")
	assert.Equal(t, runningImage(), second, "the previous image is put back and started")

	for _, suffix := range []string{"new", "previous"} {
		id, err := composeRebuildRuntime{}.ImageID(ctx, name+"-web:casaos-rebuild-"+suffix)
		assert.NilError(t, err)
		assert.Equal(t, id, "", "no provisional tag is left behind")
	}
}
