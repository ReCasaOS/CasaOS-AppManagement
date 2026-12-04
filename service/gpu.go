package service

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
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
		s.Devices = append(devices, types.DeviceMapping{Source: gpu.DevDRI, Target: gpu.DevDRI})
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
