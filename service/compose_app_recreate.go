package service

import (
	"context"
	"maps"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"go.uber.org/zap"
)

// Recreate (#398): every container of the app made again from its files as they are on disk
// now, for a Compose file or a .env changed outside the dashboard, which a restart never
// reads. Only the containers go: no Down, so the networks, the named volumes and the bind
// mounts stay; no pull, so the images are the ones already there; the Compose file is not
// written.

// beginRecreate claims the app and loads it again from its files. A file that does not load
// is refused here, before a container is touched. end releases the app.
func (a *ComposeApp) beginRecreate() (end func(), reloaded *ComposeApp, err error) {
	end, err = Begin(a.Name, "recreate")
	if err != nil {
		return nil, nil, err
	}

	if len(a.ComposeFiles) == 0 {
		end()
		return nil, nil, ErrComposeFileNotFound
	}

	// as the app list loads it: every compose file, the override, the .env and the env files
	reloaded, err = LoadComposeAppFromConfigFile(a.Name, strings.Join(a.ComposeFiles, ","))
	if err != nil {
		end()
		return nil, nil, err
	}

	return end, reloaded, nil
}

// recreate is what a start does -- the global variables, the bind folders, the missing
// devices, the GPU and its retry without NVIDIA -- with every container made again. It runs
// with the app held, which is also what keeps the Docker watch from reporting the stops.
func (a *ComposeApp) recreate(ctx context.Context, service composeCreateStarter) error {
	go PublishEventWrapper(ctx, common.EventTypeAppRestartBegin, nil)

	defer PublishEventWrapper(ctx, common.EventTypeAppRestartEnd, nil)

	// the user wants the app running, as a start does
	clearAppStopped(a.Name)

	err := a.prepareSources()
	if err == nil {
		err = a.up(ctx, recreateAll{service}, false)
	}
	if err != nil {
		go PublishEventWrapper(ctx, common.EventTypeAppRestartError, map[string]string{
			common.PropertyTypeMessage.Name: err.Error(),
		})

		logger.Error("failed to recreate compose app", zap.Error(err), zap.String("name", a.Name))
	}
	return err
}

// recreateAll is compose recreating every container, as `up --force-recreate --pull never`.
// Every service is targeted (no Services), so Recreate is the policy of each;
// RecreateDependencies is set too so that no service is left to "diverged" if a caller ever
// names some. Inherit is what the CLI sets unless --renew-anon-volumes: without it the
// library gives a recreated container new anonymous volumes and leaves its data in the old
// ones. Create pulls an image that is missing, or one whose pull_policy says always or
// refresh: never keeps the images that are there, and an image that is not is an error
// before any container is made. The pull policy is not part of compose's config hash.
type recreateAll struct{ composeCreateStarter }

func (s recreateAll) Create(ctx context.Context, project *types.Project, options api.CreateOptions) error {
	options.Recreate, options.RecreateDependencies = api.RecreateForce, api.RecreateForce
	options.Inherit = true

	// a copy: the project is the app's
	noPull := *project
	noPull.Services = maps.Clone(project.Services)
	for name, service := range noPull.Services {
		service.PullPolicy = types.PullPolicyNever
		noPull.Services[name] = service
	}
	return s.composeCreateStarter.Create(ctx, &noPull, options)
}
