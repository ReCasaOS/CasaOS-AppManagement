package service

import (
	"strconv"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/compose-spec/compose-go/v2/types"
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
