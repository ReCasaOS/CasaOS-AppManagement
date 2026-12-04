package service

import (
	"context"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	dockertypes "github.com/docker/docker/api/types"
	"go.uber.org/zap"
)

// gpuStartFailed reports a container Docker could not start (its device vanished): it is not
// running and carries an error. A container stopped by the person has an empty State.Error.
func gpuStartFailed(c dockertypes.ContainerJSON) bool {
	return c.ContainerJSONBase != nil && c.State != nil && !c.State.Running && c.State.Error != ""
}

// Seams so tests need no Docker socket.
var (
	gpuRecoveryList    = func(ctx context.Context, s *ComposeService) (map[string]*ComposeApp, error) { return s.List(ctx) }
	gpuRecoveryInspect = inspectGPUContainers
	gpuRecoveryStart   = func(ctx context.Context, a *ComposeApp) error {
		// SetStatus assigns into the event properties, so give it an empty set
		return a.SetStatus(common.WithProperties(ctx, map[string]string{}), codegen.RequestComposeAppStatusStart)
	}
)

// inspectGPUContainers inspects the containers of the services that ask for the GPU.
func inspectGPUContainers(ctx context.Context, a *ComposeApp) ([]dockertypes.ContainerJSON, error) {
	apiService, dockerClient, err := apiService()
	if err != nil {
		return nil, err
	}
	defer dockerClient.Close()

	summaries, err := apiService.Ps(ctx, a.Name, api.PsOptions{All: true})
	if err != nil {
		return nil, err
	}

	var out []dockertypes.ContainerJSON
	for _, id := range gpuContainerIDs(a, summaries) {
		c, err := MyService.Docker().DescribeContainer(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, nil
}

// gpuContainerIDs keeps the containers that belong to a service asking for the GPU.
func gpuContainerIDs(a *ComposeApp, summaries []api.ContainerSummary) []string {
	var ids []string
	for _, summary := range summaries {
		if svc, ok := a.Services[summary.Service]; ok && gpuWanted(svc) {
			ids = append(ids, summary.ID)
		}
	}
	return ids
}

// RecoverGPUApps re-creates, once per app and process life, an app that asks for the GPU and
// whose container Docker could not start again at boot. An app the person stopped is left alone.
// It waits for the storage pass to be done (it holds apps back until /DATA is mounted, or its
// window ends), and ends for good after its first complete pass: one with no list or inspect error.
func (s *ComposeService) RecoverGPUApps(ctx context.Context) {
	if s.gpuDone.Load() || !s._recoveryDone.Load() {
		return
	}
	// the storage pass may still be inside its start loop: run on a later tick
	if !s.recoveryMu.TryLock() {
		return
	}
	defer s.recoveryMu.Unlock()

	apps, err := gpuRecoveryList(ctx, s)
	if err != nil {
		logger.Error("failed to list compose apps for GPU recovery", zap.Error(err))
		return
	}

	complete := true
	for name, app := range apps {
		if app == nil || !app.wantsGPU() || isAppStoppedByUser(name) || s.gpuAttempted(name) {
			continue
		}

		containers, err := gpuRecoveryInspect(ctx, app)
		if err != nil {
			logger.Error("failed to inspect GPU app containers", zap.Error(err), zap.String("name", name))
			complete = false
			continue
		}

		failed := false
		for _, c := range containers {
			if gpuStartFailed(c) {
				failed = true
				break
			}
		}
		// marked before the start: it can outlast the 15 s cron period
		if !failed || !s.markGPUAttempt(name) {
			continue
		}

		logger.Info("re-creating GPU app Docker could not start", zap.String("name", name))
		if err := gpuRecoveryStart(ctx, app); err != nil {
			logger.Error("failed to re-create GPU app", zap.Error(err), zap.String("name", name))
		}
	}

	if complete {
		s.gpuDone.Store(true)
	}
}

func (s *ComposeService) gpuAttempted(name string) bool {
	s.gpuMu.Lock()
	defer s.gpuMu.Unlock()
	return s.gpuTried[name]
}

// markGPUAttempt records the attempt and reports false if one was already made.
func (s *ComposeService) markGPUAttempt(name string) bool {
	s.gpuMu.Lock()
	defer s.gpuMu.Unlock()
	if s.gpuTried[name] {
		return false
	}
	if s.gpuTried == nil {
		s.gpuTried = map[string]bool{}
	}
	s.gpuTried[name] = true
	return true
}
