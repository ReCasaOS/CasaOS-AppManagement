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

	_, _, err = (&ComposeApp{Name: "web", ComposeFiles: []string{"unused"}}).beginRecreate()
	assert.Assert(t, errors.As(err, new(ErrAppBusy)), err)
}

// Files that do not load are refused before anything else, and the app is let go. No compose
// service reaches beginRecreate: it cannot touch a container.
func TestRecreateRefusesFilesThatDoNotLoad(t *testing.T) {
	file := filepath.Join(t.TempDir(), "docker-compose.yml")
	assert.NilError(t, os.WriteFile(file, []byte("services:\n  app:\n    image: [\n"), 0o600))

	_, _, err := (&ComposeApp{Name: "web", ComposeFiles: []string{file}}).beginRecreate()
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

	end, reloaded, err := (&ComposeApp{Name: "web", ComposeFiles: []string{file}}).beginRecreate()
	assert.NilError(t, err)
	assert.Equal(t, reloaded.Services["app"].Image, "app:2")

	_, err = Begin("web", "update")
	assert.Assert(t, errors.As(err, new(ErrAppBusy)), "the app must stay held while it is recreated")
	end()
}
