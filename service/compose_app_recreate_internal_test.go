package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"
	"gotest.tools/v3/assert"
)

// A recreate makes every container again, keeps the anonymous volumes as the CLI does, and
// removes no orphan: an unknown container of the project is an adopted one.
func TestRecreateForcesEveryContainerAndKeepsAnonymousVolumes(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	setRuntimePathForTest(t)

	app := &ComposeApp{Name: "web", Services: types.Services{
		"app": {Name: "app", Image: "app:latest", PullPolicy: types.PullPolicyAlways},
	}}
	compose := &fakeCompose{}
	assert.NilError(t, app.recreate(context.Background(), compose))

	assert.DeepEqual(t, compose.calls, []string{"create", "start"})
	options := compose.createOpts[0]
	assert.Equal(t, options.Recreate, api.RecreateForce)
	assert.Equal(t, options.RecreateDependencies, api.RecreateForce)
	assert.Assert(t, options.Inherit, "a recreated container must keep its anonymous volumes")
	assert.Assert(t, !options.RemoveOrphans)
	assert.Equal(t, len(options.Services), 0, "every service is recreated")
	assert.Equal(t, compose.created.Services["app"].PullPolicy, types.PullPolicyNever, "a recreate pulls nothing")
	assert.Equal(t, app.Services["app"].PullPolicy, types.PullPolicyAlways, "the app's own project is left as it is")
}

// A recreate is a start: the stop the user asked for earlier is over.
func TestRecreateClearsTheStoppedMarker(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	setRuntimePathForTest(t)

	markAppStopped("web")
	assert.NilError(t, (&ComposeApp{Name: "web"}).recreate(context.Background(), &fakeCompose{}))
	assert.Assert(t, !isAppStoppedByUser("web"))
}

// A create that fails is the answer, and nothing is started.
func TestRecreateReportsAFailedCreate(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	setRuntimePathForTest(t)

	refused := errors.New("port is already allocated")
	compose := &fakeCompose{createErr: refused}
	assert.ErrorIs(t, (&ComposeApp{Name: "web"}).recreate(context.Background(), compose), refused)
	assert.Assert(t, !compose.startCalled)
}

// Another operation on the app refuses the recreate, with ErrAppBusy (409).
func TestRecreateIsRefusedWhileTheAppIsHeld(t *testing.T) {
	end, err := Begin("web", "update")
	assert.NilError(t, err)
	defer end()

	_, _, err = (&ComposeApp{Name: "web", ComposeFiles: []string{"unused"}}).beginRecreate(context.Background(), imageDaemon{})
	assert.Assert(t, errors.As(err, new(ErrAppBusy)), err)
}

// Files that do not load are refused before anything else, and the app is let go. No compose
// service reaches beginRecreate: it cannot touch a container.
func TestRecreateRefusesFilesThatDoNotLoad(t *testing.T) {
	file := filepath.Join(t.TempDir(), "docker-compose.yml")
	assert.NilError(t, os.WriteFile(file, []byte("services:\n  app:\n    image: [\n"), 0o600))

	_, _, err := (&ComposeApp{Name: "web", ComposeFiles: []string{file}}).beginRecreate(context.Background(), imageDaemon{})
	assert.Assert(t, err != nil)
	assert.Assert(t, !errors.As(err, new(ErrAppBusy)), err)

	end, err := Begin("web", "update")
	assert.NilError(t, err, "a refused recreate must let the app go")
	end()
}

// The app is read again from its files, as they are now, and stays held until end.
func TestRecreateReadsTheFilesAgain(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "docker-compose.yml")
	assert.NilError(t, os.WriteFile(file, []byte("name: web\nservices:\n  app:\n    image: app:${TAG}\n"), 0o600))
	assert.NilError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("TAG=2\n"), 0o600))

	// the image the files name now is not on the box: refused, and the app let go
	_, _, err := (&ComposeApp{Name: "web", ComposeFiles: []string{file}}).beginRecreate(context.Background(), imageDaemon{"app:1": true})
	assert.ErrorContains(t, err, "app:2")

	end, reloaded, err := (&ComposeApp{Name: "web", ComposeFiles: []string{file}}).beginRecreate(context.Background(), imageDaemon{"app:2": true})
	assert.NilError(t, err)
	assert.Equal(t, reloaded.Services["app"].Image, "app:2")

	_, err = Begin("web", "update")
	assert.Assert(t, errors.As(err, new(ErrAppBusy)), "the app must stay held while it is recreated")
	end()
}

// An anonymous volume or a tmpfs has no folder on the host: it is compose's, and a start or a
// recreate of an app that has one must not fail on making a folder named "".
func TestPrepareSourcesMakesFoldersOnlyForBindMounts(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "docker-compose.yml")
	bind := filepath.Join(dir, "data")
	assert.NilError(t, os.WriteFile(file, []byte("name: web\nservices:\n  app:\n    image: app:latest\n    volumes:\n      - /cache\n      - "+filepath.ToSlash(bind)+":/data\n      - type: tmpfs\n        target: /tmp\n"), 0o600))

	app, err := LoadComposeAppFromConfigFile("web", file)
	assert.NilError(t, err)
	assert.NilError(t, app.prepareSources())
	_, err = os.Stat(bind)
	assert.NilError(t, err, "a bind mount's folder is still made")
}

// imageDaemon answers the images it holds.
type imageDaemon map[string]bool

func (d imageDaemon) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if d[ref] {
		return client.ImageInspectResult{}, nil
	}
	return client.ImageInspectResult{}, errors.New("No such image: " + ref)
}

// A recreate pulls nothing: an image the box does not hold is refused before anything is
// stopped, the image of a service, of a built one or of an image volume alike.
func TestRecreateRefusesAnImageTheBoxDoesNotHold(t *testing.T) {
	app := &ComposeApp{Name: "web", Services: types.Services{
		"app":   {Name: "app", Image: "app:2"},
		"built": {Name: "built", Build: &types.BuildConfig{Context: "."}},
		"site":  {Name: "site", Image: "nginx:1", Volumes: []types.ServiceVolumeConfig{{Type: types.VolumeTypeImage, Source: "assets:1", Target: "/a"}}},
	}}
	held := imageDaemon{"app:2": true, "web-built": true, "nginx:1": true, "assets:1": true}
	assert.NilError(t, app.imagesHeld(context.Background(), held))

	for _, missing := range []string{"app:2", "web-built", "assets:1"} {
		delete(held, missing)
		err := app.imagesHeld(context.Background(), held)
		assert.ErrorContains(t, err, missing)
		held[missing] = true
	}
}
