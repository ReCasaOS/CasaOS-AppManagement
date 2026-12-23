package service

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/ReCasaOS/CasaOS-Common/utils/file"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	dockertypes "github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"go.uber.org/zap"
)

// gpuWanted reports whether services.<name>.x-casaos.gpu is exactly the boolean true.
func gpuWanted(s types.ServiceConfig) bool {
	ex, _ := s.Extensions[common.ComposeExtensionNameXCasaOS].(map[string]interface{})
	v, _ := ex[common.ComposeExtensionPropertyNameGPU].(bool)
	return v
}

// nvidiaCardWanted is the UUID in services.<name>.x-casaos.nvidia_card of a service that asks for the
// GPU, "" for every card.
func nvidiaCardWanted(s types.ServiceConfig) string {
	if !gpuWanted(s) {
		return ""
	}
	ex, _ := s.Extensions[common.ComposeExtensionNameXCasaOS].(map[string]interface{})
	v, _ := ex[common.ComposeExtensionPropertyNameNvidiaCard].(string)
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
	case nvidiaCardWanted(s) != "":
		// one card or none: every card would be more than the file asked for
		card, found := host.NvidiaCardOf(nvidiaCardWanted(s))
		name, listed := host.NvidiaCDIName(card)
		gives := host.GivesNvidiaCard(card.UUID)
		switch {
		case !found:
			logger.Info("the chosen NVIDIA card is not on this box, so the app starts without it", zap.String("service", s.Name))
		case !gives:
			logger.Info("Docker on this box cannot give one NVIDIA card alone, so the app starts without it", zap.String("service", s.Name))
		case listed:
			s.Devices = append(slices.Clip(s.Devices), types.DeviceMapping{Source: name, Target: name, Permissions: "rwm"})
		default:
			// what the loader makes of `gpus: [{device_ids: [...]}]`; s has no request of its own here
			s.Gpus = []types.DeviceRequest{{IDs: []string{card.UUID}}}
		}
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

	// a node written by hand (renderD128) at its usual place in the container is enough: the whole
	// directory is not added next to it. A single node given another path is not enough; the whole
	// directory mapped anywhere is, as it always was.
	if !slices.ContainsFunc(s.Devices, func(d types.DeviceMapping) bool {
		return d.Source == gpu.DevDRI || (underDRI(d.Source) && underDRI(d.Target))
	}) {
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

// runsWithDRI reports whether a running container was given /dev/dri or a node under it: what
// Docker has applied, not what the file says (a missing device is filtered out at the start).
func runsWithDRI(c *dockertypes.ContainerJSON) bool {
	if c == nil || c.ContainerJSONBase == nil || c.State == nil || !c.State.Running || c.HostConfig == nil {
		return false
	}
	return slices.ContainsFunc(c.HostConfig.Devices, func(d container.DeviceMapping) bool {
		return underDRI(d.PathOnHost)
	})
}

// underDRI reports whether p is /dev/dri or a node under it.
func underDRI(p string) bool { return p == gpu.DevDRI || strings.HasPrefix(p, gpu.DevDRI+"/") }

// mapsDRI reports whether s maps /dev/dri or a node under it from the host.
func mapsDRI(s types.ServiceConfig) bool {
	return slices.ContainsFunc(s.Devices, func(d types.DeviceMapping) bool { return underDRI(d.Source) })
}

var nvidiaCDIDevice = types.DeviceMapping{Source: gpu.NvidiaCDIAll, Target: gpu.NvidiaCDIAll, Permissions: "rwm"}

// detectGPU reads the host's GPUs; a variable so tests can replace it.
var detectGPU = func() gpu.Host {
	h := gpu.Detect(gpu.SysPCI, gpu.DevDRI, gpu.FileGID)
	run := cachedNvidiaRun(context.Background(), h, nvidiaProbes(), time.Now)
	h.NVIDIA, h.NVIDIACDI, h.NVIDIACards, h.NVIDIADevices = run.state, run.cdi, run.cards, run.devices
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
	host := a.gpuOfEngine(detectGPU())
	return (*codegen.ComposeApp)(a.withGPU(host)), host
}

// gpuOfEngine is what the app's engine can give of the host's cards: Podman's API ignores a device
// request, so /dev/dri alone.
func (a *ComposeApp) gpuOfEngine(host gpu.Host) gpu.Host {
	if a.engine() == engine.Podman {
		host.NVIDIA, host.NVIDIACDI, host.NVIDIACards, host.NVIDIADevices = gpu.NvidiaNone, false, nil, nil
	}

	return host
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

// mapsDRI reports whether a service maps /dev/dri by hand without asking for the GPU.
func (a *ComposeApp) mapsDRI() bool {
	for _, s := range a.Services {
		if !gpuWanted(s) && mapsDRI(s) {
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

// gpuState is what one service has of the GPU: off if it does not ask (GPUServiceStates says `manual`
// for one that maps /dev/dri by hand and runs). A running container is
// active when it has a gpu device request or a cdi one for an NVIDIA device, or when its file asks
// NVIDIA itself; with a chosen card, only a request naming that card counts. One with /dev/dri only is
// active too, unless a restart would add NVIDIA (host ready, and for a chosen card GivesNvidiaCard):
// then it is pending. Else (no container, one not running, or one with neither) pending when the host
// can serve it (for a chosen card: DRI usable or GivesNvidiaCard), unavailable when not.
func gpuState(wanted, asksNVIDIA bool, card string, host gpu.Host, c *dockertypes.ContainerJSON) string {
	if !wanted {
		return "off"
	}
	if asksNVIDIA {
		card = "" // the derivation ignores the choice of a file that asks itself
	}
	chosen, found := host.NvidiaCardOf(card)
	ids := []string{card}
	if found {
		ids = append(ids, strconv.Itoa(chosen.Index))
	}
	if c != nil && c.ContainerJSONBase != nil && c.State != nil && c.State.Running && c.HostConfig != nil {
		for _, r := range c.HostConfig.DeviceRequests {
			named := card == "" || slices.ContainsFunc(r.DeviceIDs, func(d string) bool {
				return slices.Contains(ids, strings.TrimPrefix(d, "nvidia.com/gpu="))
			})
			if named && r.Driver == "cdi" && slices.ContainsFunc(r.DeviceIDs, isNvidiaCDI) {
				return "active"
			}
			for _, caps := range r.Capabilities {
				if named && slices.Contains(caps, "gpu") {
					return "active"
				}
			}
		}
		if asksNVIDIA {
			return "active"
		}
		restartAddsNVIDIA := host.NVIDIA == gpu.NvidiaReady && (card == "" || host.GivesNvidiaCard(card))
		for _, d := range c.HostConfig.Devices {
			if strings.HasPrefix(d.PathOnHost, "/dev/dri") && !restartAddsNVIDIA {
				return "active"
			}
		}
	}
	usable := host.Usable()
	if card != "" {
		usable = host.DRIUsable() || host.GivesNvidiaCard(card)
	}
	if usable {
		return "pending"
	}
	return "unavailable"
}

// GPUInspectServices is a seam for tests: inspectGPUServices.
var GPUInspectServices = inspectGPUServices

// inspectGPUServices inspects the containers of the services that ask for the GPU or map /dev/dri, by service name.
func inspectGPUServices(ctx context.Context, a *ComposeApp) (map[string][]dockertypes.ContainerJSON, error) {
	return inspectServicesWhere(ctx, a, gpuWanted, false)
}

// GPUInspectManual is a seam for tests: inspectManualServices.
var GPUInspectManual = inspectManualServices

// inspectManualServices inspects the containers of the services that only map /dev/dri by hand,
// for the status of one app. Never an error: what it cannot read hides nothing of the others.
func inspectManualServices(ctx context.Context, a *ComposeApp) map[string][]dockertypes.ContainerJSON {
	out, err := inspectServicesWhere(ctx, a, func(s types.ServiceConfig) bool { return !gpuWanted(s) && mapsDRI(s) }, true)
	if err != nil {
		logger.Error("failed to inspect the containers of an app that maps /dev/dri by hand", zap.Error(err), zap.String("name", a.Name))
	}
	return out
}

// inspectServicesWhere inspects the containers of the services keep accepts. With lenient, a container
// that cannot be inspected is logged and left out, and the others are still read.
func inspectServicesWhere(ctx context.Context, a *ComposeApp, keep func(types.ServiceConfig) bool, lenient bool) (map[string][]dockertypes.ContainerJSON, error) {
	apiService, dockerClient, err := apiService(a.engine())
	if err != nil {
		return nil, err
	}
	defer dockerClient.Close()

	summaries, err := apiService.Ps(ctx, a.Name, api.PsOptions{All: true})
	if err != nil {
		return nil, err
	}

	out := map[string][]dockertypes.ContainerJSON{}
	for name, ids := range containerIDsWhere(a, summaries, keep) {
		for _, id := range ids {
			c, err := MyService.Docker().DescribeContainer(ctx, id)
			if err != nil {
				if lenient {
					logger.Error("failed to inspect a container that maps /dev/dri by hand", zap.Error(err), zap.String("name", a.Name), zap.String("container", id))
					continue
				}
				return nil, err
			}
			out[name] = append(out[name], *c)
		}
	}
	return out, nil
}

// gpuContainerIDs keeps the containers that belong to a service asking for the GPU, by service name.
func gpuContainerIDs(a *ComposeApp, summaries []api.ContainerSummary) map[string][]string {
	return containerIDsWhere(a, summaries, gpuWanted)
}

func containerIDsWhere(a *ComposeApp, summaries []api.ContainerSummary, keep func(types.ServiceConfig) bool) map[string][]string {
	ids := map[string][]string{}
	for _, summary := range summaries {
		if svc, ok := a.Services[summary.Service]; ok && keep(svc) {
			ids[summary.Service] = append(ids[summary.Service], summary.ID)
		}
	}
	return ids
}

// GPUServiceStates gives the GPU state of every service of a. A service with several containers
// is active as soon as one of them has the GPU. Docker is asked only if a service asks for it; if
// it fails the answer is logged and the states are those of an app with no container.
func GPUServiceStates(ctx context.Context, a *ComposeApp, host gpu.Host) map[string]string {
	host = a.gpuOfEngine(host)
	var containers map[string][]dockertypes.ContainerJSON
	if a.wantsGPU() {
		var err error
		if containers, err = GPUInspectServices(ctx, a); err != nil {
			logger.Error("failed to inspect the containers of an app for its GPU state", zap.Error(err), zap.String("name", a.Name))
			containers = nil
		}
	}
	if a.mapsDRI() {
		if containers == nil {
			containers = map[string][]dockertypes.ContainerJSON{}
		}
		for name, list := range GPUInspectManual(ctx, a) {
			containers[name] = append(containers[name], list...)
		}
	}

	states := make(map[string]string, len(a.Services))
	for name, svc := range a.Services {
		wanted, asks, card := gpuWanted(svc), asksNVIDIAItself(svc), nvidiaCardWanted(svc)
		state := gpuState(wanted, asks, card, host, nil)
		for i := range containers[name] {
			if s := gpuState(wanted, asks, card, host, &containers[name][i]); s == "active" {
				state = s
			} else if !wanted && runsWithDRI(&containers[name][i]) {
				state = "manual"
			}
		}
		states[name] = state
	}
	return states
}

// GPUAppHasCard reports whether a running container of a was given the GPU. Unlike GPUServiceStates
// it hands Docker's error back: a list of the apps that have the card must not take a failure for a no.
func GPUAppHasCard(ctx context.Context, a *ComposeApp, host gpu.Host) (bool, error) {
	host = a.gpuOfEngine(host)
	if !a.wantsGPU() {
		return false, nil
	}
	containers, err := GPUInspectServices(ctx, a)
	if err != nil {
		return false, err
	}
	for name, svc := range a.Services {
		for i := range containers[name] {
			// no card: an app running with every card has one, whatever its file chose
			if gpuState(gpuWanted(svc), asksNVIDIAItself(svc), "", host, &containers[name][i]) == "active" {
				return true, nil
			}
		}
	}
	return false, nil
}
