package service

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/ReCasaOS/CasaOS-Common/utils/file"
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

// withGPU returns s unchanged when it does not ask for the GPU or the host cannot serve it. Else it
// returns a copy with /dev/dri and the render-node groups added (when the host has DRI nodes for
// it) and the NVIDIA card requested (when Docker can give it and s does not ask for it itself).
// Never mutates s's slices.
func withGPU(s types.ServiceConfig, host gpu.Host) types.ServiceConfig {
	if !gpuWanted(s) {
		return s
	}
	switch {
	case host.NVIDIA != gpu.NvidiaReady || asksNVIDIAItself(s):
	case host.NVIDIACDI:
		// what the loader makes of `devices: [nvidia.com/gpu=all]`; compose sends it as a cdi device
		// request, which Docker serves without the restart `gpus: all` needs
		s.Devices = append(append(make([]types.DeviceMapping, 0, len(s.Devices)+1), s.Devices...), nvidiaCDIDevice)
	default:
		// what the loader makes of `gpus: all`; compose adds the gpu capability when it sends it
		s.Gpus = append(make([]types.DeviceRequest, 0, len(s.Gpus)+1), s.Gpus...)
		s.Gpus = append(s.Gpus, types.DeviceRequest{Count: -1})
	}
	if !host.DRIUsable() {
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
		s.Devices = append(devices, driDevices(host)...)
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

// byPathExists tells whether a udev link exists; a variable so tests need no /dev.
var byPathExists = func(p string) bool { _, err := os.Stat(p); return err == nil }

// driDevices is the /dev/dri folder; with a card kept for virtual machines it is each free card's
// render node through its by-path link (the link follows the card, so the reserved one is never
// handed out), and the folder again when a free card has no such link.
// "rwm" is what compose-go sets for a device written in a file; the daemon takes the field
// verbatim, and an empty one gives the container the node without cgroup access.
func driDevices(host gpu.Host) []types.DeviceMapping {
	folder := []types.DeviceMapping{{Source: gpu.DevDRI, Target: gpu.DevDRI, Permissions: "rwm"}}
	if len(host.Reserved) == 0 {
		return folder
	}
	var nodes []types.DeviceMapping
	for _, c := range host.Cards {
		if c.RenderNode == "" {
			continue
		}
		if !byPathExists(c.ByPathRender()) {
			return folder
		}
		nodes = append(nodes, types.DeviceMapping{Source: c.ByPathRender(), Target: c.RenderNode, Permissions: "rwm"})
	}
	if len(nodes) == 0 {
		return folder
	}
	return nodes
}

var nvidiaCDIDevice = types.DeviceMapping{Source: gpu.NvidiaCDIAll, Target: gpu.NvidiaCDIAll, Permissions: "rwm"}

// detectGPU reads the host's GPUs; a variable so tests can replace it.
var detectGPU = func() gpu.Host {
	h := gpu.Detect(gpu.SysPCI, gpu.DevDRI, gpu.ReservedFile, gpu.FileGID)
	return withNvidiaProbe(h, func(h gpu.Host) (string, bool) {
		return cachedNvidia(context.Background(), h, nvidiaProbes(), time.Now)
	})
}

// withNvidiaProbe sets h's NVIDIA state from probe, which is not run (the state stays none) when
// every NVIDIA card is kept for virtual machines.
func withNvidiaProbe(h gpu.Host, probe func(gpu.Host) (string, bool)) gpu.Host {
	if !h.AllNvidiaReserved() {
		h.NVIDIA, h.NVIDIACDI = probe(h)
	}
	return h
}

// forCompose is the project compose is handed: a itself unless a service asks for the GPU.
func (a *ComposeApp) forCompose() *codegen.ComposeApp {
	project, _ := a.forComposeOn()
	return project
}

// forComposeOn is forCompose and the host it was derived for (the zero Host, never read, when
// no service asks).
func (a *ComposeApp) forComposeOn() (*codegen.ComposeApp, gpu.Host) {
	if !a.wantsGPU() {
		return (*codegen.ComposeApp)(a), gpu.Host{}
	}
	host := detectGPU()
	return (*codegen.ComposeApp)(a.withGPU(host)), host
}

// withoutOurNVIDIA is the project to create and start again when the start of project failed
// after its Create went through, and project carries an NVIDIA request the derivation added: a
// `ready` Docker could not serve (no GPU vendor in CDI) must not leave the app down. It is
// project derived for host without NVIDIA, so /dev/dri stays. nil when there is nothing to retry:
// success, a start that only did not confirm, a cancelled caller, or no request of ours.
func (a *ComposeApp) withoutOurNVIDIA(ctx context.Context, project *codegen.ComposeApp, host gpu.Host, startErr error) *codegen.ComposeApp {
	if startErr == nil || errors.Is(startErr, errUpNotConfirmed) || ctx.Err() != nil || !a.addedNVIDIA(project) {
		return nil
	}
	logger.Error("the app would not start with the NVIDIA card, so it is created and started again without it", zap.String("name", a.Name), zap.Error(startErr))
	host.NVIDIA = gpu.NvidiaNone
	return (*codegen.ComposeApp)(a.withGPU(host))
}

// addedNVIDIA reports whether project, derived from a, has a service with a device request or an
// NVIDIA CDI device a's own file does not have.
func (a *ComposeApp) addedNVIDIA(project *codegen.ComposeApp) bool {
	for name, s := range project.Services {
		if len(s.Gpus) > len(a.Services[name].Gpus) || nvidiaCDIDevices(s) > nvidiaCDIDevices(a.Services[name]) {
			return true
		}
	}
	return false
}

func nvidiaCDIDevices(s types.ServiceConfig) (n int) {
	for _, d := range s.Devices {
		if isNvidiaCDI(d.Source) {
			n++
		}
	}
	return n
}

func isNvidiaCDI(name string) bool { return strings.HasPrefix(name, "nvidia.com/gpu=") }

// keepsDevice is the device filter of prepareSources and PullAndInstall: d's host path exists, or
// d names an NVIDIA CDI device (not a path) for a service that asks for the GPU, so the derivation
// sees the card the file chose.
func keepsDevice(s types.ServiceConfig, d types.DeviceMapping) bool {
	return (gpuWanted(s) && d.Source == d.Target && isNvidiaCDI(d.Source)) || !file.CheckNotExist(d.Source)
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
	var services types.Services // made on the first service that changes
	for name, s := range a.Services {
		if d := withGPU(s, host); !reflect.DeepEqual(d, s) {
			if services == nil {
				services = make(types.Services, len(a.Services))
				for n, o := range a.Services {
					services[n] = o
				}
			}
			services[name] = d
		}
	}
	if services == nil {
		return a
	}
	c := *a
	c.Services = services
	return &c
}

// composeStopCreateStarter is what throughCreate needs of api.Compose.
type composeStopCreateStarter interface {
	composeCreateStarter
	Stop(ctx context.Context, projectName string, options api.StopOptions) error
}

// createWatch records whether compose's Create went through, which tells a re-create that never
// reached the containers from one whose start failed.
type createWatch struct {
	composeCreateStarter
	created bool
}

func (w *createWatch) Create(ctx context.Context, project *types.Project, options api.CreateOptions) error {
	err := w.composeCreateStarter.Create(ctx, project, options)
	if err == nil { // sticky: a failed second Create (up's retry without NVIDIA) follows one that went through
		w.created = true
	}
	return err
}

// throughCreate starts (stopFirst: restarts) an app that asks for the GPU by reloading it from its
// file and running it through creation, so a GPU that came back is given and one that vanished is
// dropped; compose re-creates a container only if its configuration diverged.
//
// handled is false for an app that does not ask, and for one whose re-create failed before compose
// created its containers (reload, sources, Create; logged): the caller then does its plain
// Start/Restart, as for any app. A Restart may have stopped the app by then; compose's Restart
// restarts stopped containers too, so it still ends started.
func (a *ComposeApp) throughCreate(ctx context.Context, service composeStopCreateStarter, stopFirst bool) (handled bool, err error) {
	if !a.wantsGPU() {
		return false, nil
	}
	fallBack := func(err error) (bool, error) {
		logger.Error("GPU app could not be re-created, so it is started as it is", zap.Error(err), zap.String("name", a.Name))
		return false, nil
	}
	if len(a.ComposeFiles) == 0 {
		return fallBack(errors.New("compose app has no compose file to reload"))
	}

	reloaded, err := LoadComposeAppFromConfigFile(a.Name, strings.Join(a.ComposeFiles, ","))
	if err != nil {
		return fallBack(err)
	}

	if stopFirst {
		if err := service.Stop(ctx, a.Name, api.StopOptions{}); err != nil {
			return true, err
		}
	}

	if err := reloaded.prepareSources(); err != nil {
		return fallBack(err)
	}

	watch := &createWatch{composeCreateStarter: service}
	err = reloaded.up(ctx, watch, false)
	switch {
	case err == nil:
		return true, nil
	case !watch.created:
		return fallBack(err)
	case stopFirst && errors.Is(err, errUpNotConfirmed):
		// a plain Restart does not wait, so a start that only did not confirm is its success; a
		// plain Start reports it, and so does this one
		return true, nil
	}
	return true, err
}

// GPUHost reads the host's GPUs; a variable so route tests can replace it.
var GPUHost = func() gpu.Host { return detectGPU() }

// gpuState is what one service has of the GPU: off if it does not ask. A running container is
// active when it has a gpu device request or a cdi one for an NVIDIA device, or when its file asks
// NVIDIA itself; one with /dev/dri only is active too, unless the host's NVIDIA is ready: then a
// restart would add the card, and it is pending. Else (no container, one not running, or one with neither) pending when the host can
// serve it, unavailable when not.
func gpuState(wanted, asksNVIDIA bool, host gpu.Host, c *dockertypes.ContainerJSON) string {
	if !wanted {
		return "off"
	}
	if c != nil && c.ContainerJSONBase != nil && c.State != nil && c.State.Running && c.HostConfig != nil {
		for _, r := range c.HostConfig.DeviceRequests {
			if r.Driver == "cdi" && slices.ContainsFunc(r.DeviceIDs, isNvidiaCDI) {
				return "active"
			}
			for _, caps := range r.Capabilities {
				if slices.Contains(caps, "gpu") {
					return "active"
				}
			}
		}
		if asksNVIDIA {
			return "active"
		}
		for _, d := range c.HostConfig.Devices {
			if strings.HasPrefix(d.PathOnHost, "/dev/dri") && host.NVIDIA != gpu.NvidiaReady {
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

// inspectGPUServices inspects the containers of every service, by service name.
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
	for name, ids := range serviceContainerIDs(a, summaries) {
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

// serviceContainerIDs keeps the containers that belong to a service of a, by service name.
func serviceContainerIDs(a *ComposeApp, summaries []api.ContainerSummary) map[string][]string {
	ids := map[string][]string{}
	for _, summary := range summaries {
		if _, ok := a.Services[summary.Service]; ok {
			ids[summary.Service] = append(ids[summary.Service], summary.ID)
		}
	}
	return ids
}

// usesCard reports whether c is running or paused with a graphics card: a /dev/dri or /dev/nvidia*
// device, an NVIDIA or gpu-capable device request, or an NVIDIA CDI id. It is read from the
// container, whatever asked for the card (our switch or the app's own keys).
func usesCard(c *dockertypes.ContainerJSON) bool {
	if c == nil || c.ContainerJSONBase == nil || c.State == nil || !(c.State.Running || c.State.Paused) || c.HostConfig == nil {
		return false
	}
	for _, d := range c.HostConfig.Devices {
		if p := d.PathOnHost; p == "/dev/dri" || strings.HasPrefix(p, "/dev/dri/") || strings.HasPrefix(p, "/dev/nvidia") {
			return true
		}
	}
	for _, r := range c.HostConfig.DeviceRequests {
		if r.Driver == "nvidia" || slices.ContainsFunc(r.DeviceIDs, isNvidiaCDI) || slices.ContainsFunc(r.Capabilities, func(caps []string) bool { return slices.Contains(caps, "gpu") }) {
			return true
		}
	}
	return false
}

// ServiceGPU is what the box says of one service: its GPU state and whether a container of it
// holds a card now.
type ServiceGPU struct {
	State    string
	UsesCard bool
}

// GPUServiceStates gives the GPU state of every service of a, and whether it uses a card. A service
// with several containers is active as soon as one of them has the GPU, and uses a card as soon as
// one does. If Docker fails the answer is logged and the services are those of an app with no container.
func GPUServiceStates(ctx context.Context, a *ComposeApp, host gpu.Host) map[string]ServiceGPU {
	containers, err := GPUInspectServices(ctx, a)
	if err != nil {
		logger.Error("failed to inspect the containers of an app for its GPU state", zap.Error(err), zap.String("name", a.Name))
		containers = nil
	}

	states := make(map[string]ServiceGPU, len(a.Services))
	for name, svc := range a.Services {
		wanted, asks := gpuWanted(svc), asksNVIDIAItself(svc)
		out := ServiceGPU{State: gpuState(wanted, asks, host, nil)}
		for i := range containers[name] {
			if s := gpuState(wanted, asks, host, &containers[name][i]); s == "active" {
				out.State = s
			}
			out.UsesCard = out.UsesCard || usesCard(&containers[name][i])
		}
		states[name] = out
	}
	return states
}
