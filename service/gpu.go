package service

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	dockertypes "github.com/docker/docker/api/types"
	"go.uber.org/zap"
)

// gpuWanted reports whether services.<name>.x-casaos.gpu is exactly the boolean true.
func gpuWanted(s types.ServiceConfig) bool {
	ex, _ := s.Extensions[common.ComposeExtensionNameXCasaOS].(map[string]interface{})
	v, _ := ex[common.ComposeExtensionPropertyNameGPU].(bool)
	return v
}

// withGPU returns s unchanged unless it asks for the GPU and the host can serve it;
// otherwise a copy with /dev/dri and the render-node groups added. Never mutates s's slices.
func withGPU(s types.ServiceConfig, host gpu.Host) types.ServiceConfig {
	if !gpuWanted(s) || !host.Usable() {
		return s
	}

	hasDRI := false
	for _, d := range s.Devices {
		if d.Source == gpu.DevDRI {
			hasDRI = true
		}
	}
	if !hasDRI {
		devices := make([]types.DeviceMapping, 0, len(s.Devices)+1)
		devices = append(devices, s.Devices...)
		// "rwm" is what compose-go sets for a device written in a file; the daemon takes the field
		// verbatim, and an empty one gives the container the node without cgroup access
		s.Devices = append(devices, types.DeviceMapping{Source: gpu.DevDRI, Target: gpu.DevDRI, Permissions: "rwm"})
	}

	groups := make([]string, 0, len(s.GroupAdd)+len(host.RenderNodes))
	groups = append(groups, s.GroupAdd...)
	have := map[string]bool{}
	for _, g := range groups {
		have[g] = true
	}
	for _, n := range host.RenderNodes {
		if n.GID <= 0 {
			continue
		}
		if g := strconv.Itoa(n.GID); !have[g] {
			have[g] = true
			groups = append(groups, g)
		}
	}
	s.GroupAdd = groups
	return s
}

// detectGPU reads the host's GPUs; a variable so tests can replace it.
var detectGPU = func() gpu.Host { return gpu.Detect(gpu.SysPCI, gpu.DevDRI, gpu.FileGID) }

// forCompose is the project compose is handed: a itself unless a service asks for the GPU.
func (a *ComposeApp) forCompose() *codegen.ComposeApp {
	if !a.wantsGPU() {
		return (*codegen.ComposeApp)(a)
	}
	return (*codegen.ComposeApp)(a.withGPU(detectGPU()))
}

// wantsGPU reports whether at least one service asks for the GPU.
func (a *ComposeApp) wantsGPU() bool {
	for _, s := range a.Services {
		if gpuWanted(s) {
			return true
		}
	}
	return false
}

// withGPU returns a itself when there is nothing to derive, else a shallow copy whose
// Services map is new and whose requesting services are replaced.
func (a *ComposeApp) withGPU(host gpu.Host) *ComposeApp {
	if !host.Usable() || !a.wantsGPU() {
		return a
	}
	c := *a
	c.Services = make(types.Services, len(a.Services))
	for name, s := range a.Services {
		c.Services[name] = withGPU(s, host)
	}
	return &c
}

// composeStopCreateStarter is what throughCreate needs of api.Compose.
type composeStopCreateStarter interface {
	composeCreateStarter
	Stop(ctx context.Context, projectName string, options api.StopOptions) error
}

// throughCreate starts (stopFirst: restarts) an app that asks for the GPU by reloading it from its
// file and running it through creation, so a GPU that came back is given and one that vanished is
// dropped; compose re-creates a container only if its configuration diverged. handled is false,
// and service untouched, for an app that does not ask: the caller keeps its plain Start/Restart.
func (a *ComposeApp) throughCreate(ctx context.Context, service composeStopCreateStarter, stopFirst bool) (handled bool, err error) {
	if !a.wantsGPU() {
		return false, nil
	}
	if len(a.ComposeFiles) == 0 {
		return true, errors.New("compose app has no compose file to reload")
	}

	reloaded, err := LoadComposeAppFromConfigFile(a.Name, strings.Join(a.ComposeFiles, ","))
	if err != nil {
		return true, err
	}

	if stopFirst {
		if err := service.Stop(ctx, a.Name, api.StopOptions{}); err != nil {
			return true, err
		}
	}

	// A wait that only ran out of time, or a one-shot container that exited 0, is not a failed
	// start (a plain Restart reports success there); same filter as git_runtime's Start.
	if err := reloaded.upWithCheckRequire(ctx, service, false); err != nil && !errors.Is(err, errUpNotConfirmed) {
		return true, err
	}
	return true, nil
}

// GPUHost reads the host's GPUs; a variable so route tests can replace it.
var GPUHost = func() gpu.Host { return detectGPU() }

// gpuState is what one service has of the GPU: off if it does not ask; active if its container
// already has a /dev/dri device; else pending when the host can serve it, unavailable when not.
func gpuState(wanted bool, host gpu.Host, c *dockertypes.ContainerJSON) string {
	if !wanted {
		return "off"
	}
	if c != nil && c.ContainerJSONBase != nil && c.HostConfig != nil {
		for _, d := range c.HostConfig.Devices {
			if strings.HasPrefix(d.PathOnHost, "/dev/dri") {
				return "active"
			}
		}
	}
	if host.Usable() {
		return "pending"
	}
	return "unavailable"
}

// GPUInspectServices is a seam for tests: inspectGPUServices.
var GPUInspectServices = inspectGPUServices

// inspectGPUServices inspects the containers of the services that ask for the GPU, by service name.
func inspectGPUServices(ctx context.Context, a *ComposeApp) (map[string][]dockertypes.ContainerJSON, error) {
	apiService, dockerClient, err := apiService()
	if err != nil {
		return nil, err
	}
	defer dockerClient.Close()

	summaries, err := apiService.Ps(ctx, a.Name, api.PsOptions{All: true})
	if err != nil {
		return nil, err
	}

	out := map[string][]dockertypes.ContainerJSON{}
	for name, ids := range gpuContainerIDs(a, summaries) {
		for _, id := range ids {
			c, err := MyService.Docker().DescribeContainer(ctx, id)
			if err != nil {
				return nil, err
			}
			out[name] = append(out[name], *c)
		}
	}
	return out, nil
}

// gpuContainerIDs keeps the containers that belong to a service asking for the GPU, by service name.
func gpuContainerIDs(a *ComposeApp, summaries []api.ContainerSummary) map[string][]string {
	ids := map[string][]string{}
	for _, summary := range summaries {
		if svc, ok := a.Services[summary.Service]; ok && gpuWanted(svc) {
			ids[summary.Service] = append(ids[summary.Service], summary.ID)
		}
	}
	return ids
}

// GPUServiceStates gives the GPU state of every service of a. A service with several containers
// is active as soon as one of them has the GPU. Docker is asked only if a service asks for it; if
// it fails the answer is logged and the states are those of an app with no container.
func GPUServiceStates(ctx context.Context, a *ComposeApp, host gpu.Host) map[string]string {
	var containers map[string][]dockertypes.ContainerJSON
	if a.wantsGPU() {
		var err error
		if containers, err = GPUInspectServices(ctx, a); err != nil {
			logger.Error("failed to inspect the containers of an app for its GPU state", zap.Error(err), zap.String("name", a.Name))
			containers = nil
		}
	}

	states := make(map[string]string, len(a.Services))
	for name, svc := range a.Services {
		wanted := gpuWanted(svc)
		state := gpuState(wanted, host, nil)
		for i := range containers[name] {
			if s := gpuState(wanted, host, &containers[name][i]); s == "active" {
				state = s
			}
		}
		states[name] = state
	}
	return states
}
