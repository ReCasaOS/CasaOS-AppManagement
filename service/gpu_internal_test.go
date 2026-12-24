package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	dockertypes "github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
)

func gpuSvc(want bool, mod func(*types.ServiceConfig)) types.ServiceConfig {
	s := types.ServiceConfig{Name: "app", Extensions: types.Extensions{}}
	if want {
		s.Extensions["x-casaos"] = map[string]interface{}{"gpu": true}
	}
	if mod != nil {
		mod(&s)
	}
	return s
}

func hostWith(gids ...int) gpu.Host {
	var h gpu.Host
	for _, g := range gids {
		h.RenderNodes = append(h.RenderNodes, gpu.RenderNode{Path: "/dev/dri/renderD128", GID: g})
	}
	return h
}

func TestWithGPU(t *testing.T) {
	dri := types.DeviceMapping{Source: "/dev/dri", Target: "/dev/dri", Permissions: "rwm"}
	tests := []struct {
		name        string
		svc         types.ServiceConfig
		host        gpu.Host
		wantSame    bool
		wantDevices []types.DeviceMapping
		wantGroups  []string
	}{
		{name: "off, usable host", svc: gpuSvc(false, nil), host: hostWith(104), wantSame: true},
		{name: "on, empty host", svc: gpuSvc(true, nil), host: gpu.Host{}, wantSame: true},
		{name: "on, one node", svc: gpuSvc(true, nil), host: hostWith(104),
			wantDevices: []types.DeviceMapping{dri}, wantGroups: []string{"104"}},
		{name: "dri already there", host: hostWith(104),
			svc: gpuSvc(true, func(s *types.ServiceConfig) {
				s.Devices = []types.DeviceMapping{{Source: "/dev/dri", Target: "/dev/dri"}}
			}),
			wantDevices: []types.DeviceMapping{{Source: "/dev/dri", Target: "/dev/dri"}}, wantGroups: []string{"104"}},
		{name: "render node only", host: hostWith(104),
			svc: gpuSvc(true, func(s *types.ServiceConfig) {
				s.Devices = []types.DeviceMapping{{Source: "/dev/dri/renderD128", Target: "/dev/dri/renderD128"}}
			}),
			wantDevices: []types.DeviceMapping{{Source: "/dev/dri/renderD128", Target: "/dev/dri/renderD128"}},
			wantGroups:  []string{"104"}},
		{name: "render node at another path in the container", host: hostWith(104),
			svc: gpuSvc(true, func(s *types.ServiceConfig) {
				s.Devices = []types.DeviceMapping{{Source: "/dev/dri/renderD128", Target: "/dev/render"}}
			}),
			wantDevices: []types.DeviceMapping{{Source: "/dev/dri/renderD128", Target: "/dev/render"}, dri},
			wantGroups:  []string{"104"}},
		{name: "whole directory at another path in the container", host: hostWith(104),
			svc: gpuSvc(true, func(s *types.ServiceConfig) {
				s.Devices = []types.DeviceMapping{{Source: "/dev/dri", Target: "/dev/gpu", Permissions: "r"}}
			}),
			wantDevices: []types.DeviceMapping{{Source: "/dev/dri", Target: "/dev/gpu", Permissions: "r"}}, wantGroups: []string{"104"}},
		{name: "another device given a path under /dev/dri", host: hostWith(104),
			svc: gpuSvc(true, func(s *types.ServiceConfig) {
				s.Devices = []types.DeviceMapping{{Source: "/dev/video0", Target: "/dev/dri/video0"}}
			}),
			wantDevices: []types.DeviceMapping{{Source: "/dev/video0", Target: "/dev/dri/video0"}, dri}, wantGroups: []string{"104"}},
		{name: "groups merged", host: hostWith(104, 44),
			svc: gpuSvc(true, func(s *types.ServiceConfig) {
				s.GroupAdd = []string{"render", "104"}
			}),
			wantDevices: []types.DeviceMapping{dri}, wantGroups: []string{"render", "104", "44"}},
		{name: "bad gids", svc: gpuSvc(true, nil), host: hostWith(-1, 0),
			wantDevices: []types.DeviceMapping{dri}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := withGPU(tc.svc, tc.host)
			if tc.wantSame {
				if !reflect.DeepEqual(got, tc.svc) {
					t.Fatalf("service changed: %+v", got)
				}
				return
			}
			if !reflect.DeepEqual(got.Devices, tc.wantDevices) {
				t.Errorf("devices = %+v, want %+v", got.Devices, tc.wantDevices)
			}
			if !slices.Equal(got.GroupAdd, tc.wantGroups) {
				t.Errorf("group_add = %v, want %v", got.GroupAdd, tc.wantGroups)
			}
		})
	}
}

// The derived device must be what compose-go makes of the same line written in a file, since
// compose passes it to the daemon as is: an empty Permissions gives the node without cgroup access.
func TestDerivedDeviceIsTheOneAFileWouldGive(t *testing.T) {
	f := filepath.Join(t.TempDir(), "docker-compose.yml")
	if err := os.WriteFile(f, []byte(`name: web
services:
  web:
    image: alpine
    devices:
      - /dev/dri:/dev/dri
`), 0o600); err != nil {
		t.Fatal(err)
	}
	written, err := LoadComposeAppFromConfigFile("web", f)
	if err != nil {
		t.Fatal(err)
	}
	derived := withGPU(gpuSvc(true, nil), hostWith(104))
	if !reflect.DeepEqual(derived.Devices, written.Services["web"].Devices) {
		t.Fatalf("derived %+v, a file gives %+v", derived.Devices, written.Services["web"].Devices)
	}
}

func TestGPUWanted(t *testing.T) {
	ext := func(v interface{}) types.ServiceConfig {
		return types.ServiceConfig{Extensions: types.Extensions{"x-casaos": v}}
	}
	tests := map[string]struct {
		s    types.ServiceConfig
		want bool
	}{
		"true":         {ext(map[string]interface{}{"gpu": true}), true},
		"string true":  {ext(map[string]interface{}{"gpu": "true"}), false},
		"one":          {ext(map[string]interface{}{"gpu": 1}), false},
		"list":         {ext(map[string]interface{}{"gpu": []interface{}{true}}), false},
		"false":        {ext(map[string]interface{}{"gpu": false}), false},
		"x-casaos str": {ext("x"), false},
		"x-casaos nil": {ext(nil), false},
		"no x-casaos":  {types.ServiceConfig{}, false},
		"no gpu key":   {ext(map[string]interface{}{"title": "t"}), false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := gpuWanted(tc.s); got != tc.want {
				t.Errorf("gpuWanted = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWithGPUDoesNotMutate(t *testing.T) {
	devs := make([]types.DeviceMapping, 1, 8)
	devs[0] = types.DeviceMapping{Source: "/dev/x", Target: "/dev/x"}
	groups := make([]string, 1, 8)
	groups[0] = "render"
	gpus := make([]types.DeviceRequest, 0, 8) // empty with spare room: an append would write into it
	svc := gpuSvc(true, func(s *types.ServiceConfig) { s.Devices = devs; s.GroupAdd = groups; s.Gpus = gpus })
	a := &ComposeApp{Services: types.Services{"app": svc}}

	got := a.withGPU(nvidiaHost(gpu.NvidiaReady, 104))
	if len(a.Services["app"].Gpus) != 0 || !reflect.DeepEqual(gpus[:1][0], types.DeviceRequest{}) || len(got.Services["app"].Gpus) != 1 {
		t.Fatal("Gpus: original touched or copy not derived")
	}
	if got == a {
		t.Fatal("expected a copy")
	}
	if !reflect.DeepEqual(a.Services["app"].Devices, devs) || !reflect.DeepEqual(a.Services["app"].GroupAdd, groups) {
		t.Fatal("original service mutated")
	}
	if !reflect.DeepEqual(devs[:2][1], types.DeviceMapping{}) || groups[:2][1] != "" {
		t.Fatal("backing array written")
	}
	if len(got.Services["app"].Devices) != 2 || len(got.Services["app"].GroupAdd) != 2 {
		t.Fatalf("copy not derived: %+v", got.Services["app"])
	}

	b := &ComposeApp{Services: types.Services{"app": gpuSvc(false, nil)}}
	if b.wantsGPU() || b.withGPU(hostWith(104)) != b {
		t.Fatal("no requester: want same pointer")
	}
	if a.withGPU(gpu.Host{}) != a {
		t.Fatal("unusable host: want same pointer")
	}
}

func nvidiaHost(state string, gids ...int) gpu.Host {
	h := hostWith(gids...)
	h.NVIDIA = state
	return h
}

func TestWithGPUNvidia(t *testing.T) {
	dri := types.DeviceMapping{Source: "/dev/dri", Target: "/dev/dri", Permissions: "rwm"}
	card := []types.DeviceRequest{{Count: -1}}
	nvidiaOnly := gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}, NVIDIA: gpu.NvidiaReady}
	intelReady := nvidiaHost(gpu.NvidiaReady, 104)
	fileGpus := []types.DeviceRequest{{Driver: "nvidia", Count: 1, Capabilities: []string{"gpu", "video"}}}
	reservation := func(d types.DeviceRequest) func(*types.ServiceConfig) {
		return func(s *types.ServiceConfig) {
			s.Deploy = &types.DeployConfig{Resources: types.Resources{Reservations: &types.Resource{Devices: []types.DeviceRequest{d}}}}
		}
	}
	tests := []struct {
		name        string
		svc         types.ServiceConfig
		host        gpu.Host
		wantSame    bool
		wantDevices []types.DeviceMapping
		wantGroups  []string
		wantGpus    []types.DeviceRequest
	}{
		{name: "on, NVIDIA ready only", svc: gpuSvc(true, nil), host: nvidiaOnly, wantGpus: card},
		{name: "on, ready and Intel", svc: gpuSvc(true, nil), host: intelReady,
			wantDevices: []types.DeviceMapping{dri}, wantGroups: []string{"104"}, wantGpus: card},
		{name: "on, no_toolkit and Intel", svc: gpuSvc(true, nil), host: nvidiaHost(gpu.NvidiaNoToolkit, 104),
			wantDevices: []types.DeviceMapping{dri}, wantGroups: []string{"104"}},
		{name: "on, no_driver alone", svc: gpuSvc(true, nil), host: gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}, NVIDIA: gpu.NvidiaNoDriver}, wantSame: true},
		{name: "gpus: already there", svc: gpuSvc(true, func(s *types.ServiceConfig) { s.Gpus = fileGpus }), host: nvidiaOnly, wantSame: true},
		{name: "gpus: there, Intel too", svc: gpuSvc(true, func(s *types.ServiceConfig) { s.Gpus = fileGpus }), host: intelReady,
			wantDevices: []types.DeviceMapping{dri}, wantGroups: []string{"104"}, wantGpus: fileGpus},
		{name: "reservation, gpu capability", svc: gpuSvc(true, reservation(types.DeviceRequest{Capabilities: []string{"gpu"}})), host: nvidiaOnly, wantSame: true},
		{name: "reservation, nvidia driver", svc: gpuSvc(true, reservation(types.DeviceRequest{Driver: "nvidia"})), host: nvidiaOnly, wantSame: true},
		{name: "reservation of something else", svc: gpuSvc(true, reservation(types.DeviceRequest{Driver: "amd", Capabilities: []string{"tpu"}})), host: nvidiaOnly, wantGpus: card},
		{name: "runtime: nvidia", svc: gpuSvc(true, func(s *types.ServiceConfig) { s.Runtime = "nvidia" }), host: nvidiaOnly, wantSame: true},
		{name: "off, ready", svc: gpuSvc(false, nil), host: intelReady, wantSame: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := withGPU(tc.svc, tc.host)
			if tc.wantSame {
				if !reflect.DeepEqual(got, tc.svc) {
					t.Fatalf("service changed: %+v", got)
				}
				return
			}
			if !reflect.DeepEqual(got.Gpus, tc.wantGpus) {
				t.Errorf("gpus = %+v, want %+v", got.Gpus, tc.wantGpus)
			}
			if !reflect.DeepEqual(got.Devices, tc.wantDevices) {
				t.Errorf("devices = %+v, want %+v", got.Devices, tc.wantDevices)
			}
			if !slices.Equal(got.GroupAdd, tc.wantGroups) {
				t.Errorf("group_add = %v, want %v", got.GroupAdd, tc.wantGroups)
			}
		})
	}

	// every requester already asks NVIDIA itself and there is no DRI node: nothing changes
	b := &ComposeApp{Services: types.Services{"app": gpuSvc(true, func(s *types.ServiceConfig) { s.Gpus = fileGpus })}}
	if b.withGPU(nvidiaOnly) != b {
		t.Fatal("nothing to derive: want the same pointer")
	}

	// a requester on a host that can only serve NVIDIA still gets a derived project
	a := &ComposeApp{Services: types.Services{"app": gpuSvc(true, nil)}}
	if got := a.withGPU(nvidiaOnly); got == a || !reflect.DeepEqual(got.Services["app"].Gpus, card) || len(a.Services["app"].Gpus) != 0 {
		t.Fatal("expected a copy with the NVIDIA request, the original untouched")
	}
}

// compose-go loads `gpus: all` as {Count: -1}; the derived request must be that, since compose
// hands it to the daemon as is.
func TestDerivedGpuRequestIsTheOneAFileWouldGive(t *testing.T) {
	app, err := NewComposeAppFromYAML([]byte("name: a\nservices:\n  a:\n    image: alpine\n    gpus: all\n"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	derived := withGPU(gpuSvc(true, nil), nvidiaHost(gpu.NvidiaReady))
	if len(app.Services["a"].Gpus) != 1 || len(derived.Gpus) != 1 || !reflect.DeepEqual(derived.Gpus[0], app.Services["a"].Gpus[0]) {
		t.Fatalf("derived %+v, a file gives %+v", derived.Gpus, app.Services["a"].Gpus)
	}
}

// cdiHost is a host whose Docker lists nvidia.com/gpu=all.
func cdiHost(h gpu.Host) gpu.Host {
	h.NVIDIA, h.NVIDIACDI = gpu.NvidiaReady, true
	return h
}

var cdiAll = types.DeviceMapping{Source: "nvidia.com/gpu=all", Target: "nvidia.com/gpu=all", Permissions: "rwm"}

// With the CDI device listed the card is asked for through it, never through gpus: as well.
func TestWithGPUNvidiaCDI(t *testing.T) {
	dri := types.DeviceMapping{Source: "/dev/dri", Target: "/dev/dri", Permissions: "rwm"}
	nvidiaOnly := gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}}
	ownCDI := types.DeviceMapping{Source: "nvidia.com/gpu=0", Target: "nvidia.com/gpu=0", Permissions: "rwm"}
	tests := []struct {
		name        string
		svc         types.ServiceConfig
		host        gpu.Host
		wantSame    bool
		wantDevices []types.DeviceMapping
		wantGpus    []types.DeviceRequest
	}{
		{name: "ready, CDI", svc: gpuSvc(true, nil), host: cdiHost(nvidiaOnly), wantDevices: []types.DeviceMapping{cdiAll}},
		{name: "ready, runtime only", svc: gpuSvc(true, nil), host: nvidiaHost(gpu.NvidiaReady), wantGpus: []types.DeviceRequest{{Count: -1}}},
		{name: "ready, CDI and Intel", svc: gpuSvc(true, nil), host: cdiHost(hostWith(104)), wantDevices: []types.DeviceMapping{cdiAll, dri}},
		{name: "the file has nvidia.com/gpu=0", svc: gpuSvc(true, func(s *types.ServiceConfig) { s.Devices = []types.DeviceMapping{ownCDI} }),
			host: cdiHost(nvidiaOnly), wantSame: true},
		{name: "CDI but not ready", svc: gpuSvc(true, nil), host: gpu.Host{Cards: nvidiaOnly.Cards, NVIDIA: gpu.NvidiaNoToolkit, NVIDIACDI: true}, wantSame: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := withGPU(tc.svc, tc.host)
			if tc.wantSame {
				if !reflect.DeepEqual(got, tc.svc) {
					t.Fatalf("service changed: %+v", got)
				}
				return
			}
			if !reflect.DeepEqual(got.Devices, tc.wantDevices) {
				t.Errorf("devices = %+v, want %+v", got.Devices, tc.wantDevices)
			}
			if !reflect.DeepEqual(got.Gpus, tc.wantGpus) {
				t.Errorf("gpus = %+v, want %+v", got.Gpus, tc.wantGpus)
			}
		})
	}
}

// compose sends a device whose Source equals its Target and is a qualified CDI name as a `cdi`
// device request (pkg/compose/create.go); the derived one must be what a file gives.
func TestDerivedCDIDeviceIsTheOneAFileWouldGive(t *testing.T) {
	app, err := NewComposeAppFromYAML([]byte("name: a\nservices:\n  a:\n    image: alpine\n    devices:\n      - nvidia.com/gpu=all\n"), true, false)
	if err != nil {
		t.Fatal(err)
	}
	written := app.Services["a"].Devices
	if len(written) != 1 || written[0].Source != written[0].Target || written[0].Source != gpu.NvidiaCDIAll {
		t.Fatalf("a file gives %+v", written)
	}
	derived := withGPU(gpuSvc(true, nil), cdiHost(gpu.Host{}))
	if !reflect.DeepEqual(derived.Devices, written) {
		t.Fatalf("derived %+v, a file gives %+v", derived.Devices, written)
	}
}

func TestWithGPUNvidiaCDIDoesNotMutate(t *testing.T) {
	devs := make([]types.DeviceMapping, 1, 8)
	devs[0] = types.DeviceMapping{Source: "/dev/x", Target: "/dev/x"}
	a := &ComposeApp{Services: types.Services{"app": gpuSvc(true, func(s *types.ServiceConfig) { s.Devices = devs })}}
	got := a.withGPU(cdiHost(hostWith(104)))
	if !reflect.DeepEqual(a.Services["app"].Devices, devs) || !reflect.DeepEqual(devs[:3][1:], []types.DeviceMapping{{}, {}}) {
		t.Fatal("original service or its backing array written")
	}
	if len(got.Services["app"].Devices) != 3 || len(got.Services["app"].Gpus) != 0 {
		t.Fatalf("copy not derived: %+v", got.Services["app"])
	}
}

// NVIDIACDI is read in the same probe run as the state and follows it through the cache: served
// with it, kept with a kept ready, dropped when the state it went with is dropped.
func TestCachedNvidiaStateCarriesTheCDIDevice(t *testing.T) {
	logger.LogInitConsoleOnly()
	nvidia := gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}}
	probes := func(runtimes, devices []string, info error, hang <-chan struct{}) gpu.Probes {
		p := readyProbes(nil, runtimes, info, hang)
		p.Docker = func(context.Context) ([]string, []string, error) {
			if hang != nil {
				<-hang
			}
			return runtimes, devices, info
		}
		return p
	}
	cdi := []string{"nvidia.com/gpu=all"}
	type answer struct {
		state string
		cdi   bool
	}
	ask := func(p gpu.Probes, now func() time.Time) answer {
		s, c := cachedNvidia(context.Background(), nvidia, p, now)
		return answer{s, c}
	}
	R, NC := gpu.NvidiaReady, gpu.NvidiaNotConfigured

	t.Run("served, kept, then dropped", func(t *testing.T) {
		resetNvidiaCache(t, 0)
		clock := time.Unix(1000, 0)
		now := func() time.Time { return clock }
		if got := ask(probes(nil, cdi, nil, nil), now); got != (answer{R, true}) {
			t.Fatalf("CDI listed: %+v", got)
		}
		clock = clock.Add(time.Second) // within the cache: the runtime-only answer is not asked
		if got := ask(probes([]string{"nvidia"}, nil, nil, nil), now); got != (answer{R, true}) {
			t.Fatalf("cached: %+v", got)
		}
		clock = clock.Add(61 * time.Second)
		if got := ask(probes(nil, nil, errors.New("EOF"), nil), now); got != (answer{R, true}) {
			t.Fatalf("Info fails, ready kept: %+v", got)
		}
		clock = clock.Add(61 * time.Second)
		if got := ask(probes(nil, nil, errors.New("EOF"), nil), now); got != (answer{NC, false}) {
			t.Fatalf("Info fails twice: %+v", got)
		}
		clock = clock.Add(61 * time.Second)
		if got := ask(probes([]string{"nvidia"}, []string{"nvidia.com/gpu=0"}, nil, nil), now); got != (answer{R, false}) {
			t.Fatalf("runtime only: %+v", got)
		}
	})

	t.Run("deadline, then stuck", func(t *testing.T) {
		resetNvidiaCache(t, 30*time.Millisecond)
		var offset atomic.Int64
		now := func() time.Time { return time.Unix(1000, 0).Add(time.Duration(offset.Load())) }
		nvidiaProbeDeadline = 5 * time.Second
		if got := ask(probes(nil, cdi, nil, nil), now); got != (answer{R, true}) {
			t.Fatalf("CDI listed: %+v", got)
		}
		nvidiaProbeDeadline = 30 * time.Millisecond
		offset.Add(int64(61 * time.Second))
		release := make(chan struct{})
		if got := ask(probes(nil, cdi, nil, release), now); got != (answer{R, true}) {
			t.Fatalf("at the deadline, ready kept: %+v", got)
		}
		offset.Add(int64(61 * time.Second))
		if got := ask(probes(nil, cdi, nil, release), now); got != (answer{NC, false}) {
			t.Fatalf("stuck: %+v", got)
		}
		close(release)
		waitProbeReturned(t)
	})
}

// The cards and Docker's device list follow the state through the cache, as the CDI flag does.
func TestCachedNvidiaRunCarriesCardsAndDevices(t *testing.T) {
	logger.LogInitConsoleOnly()
	resetNvidiaCache(t, 0)
	nvidia := gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}}
	probes := func(uuid string, runtimes, devices []string, info error) gpu.Probes {
		p := readyProbes(nil, nil, nil, nil)
		p.SMI = func(context.Context) ([]gpu.NvidiaCard, error) {
			return []gpu.NvidiaCard{{UUID: uuid}}, nil
		}
		p.Docker = func(context.Context) ([]string, []string, error) { return runtimes, devices, info }
		return p
	}
	clock := time.Unix(1000, 0)
	now := func() time.Time { return clock }
	check := func(step string, p gpu.Probes, state, uuid string, devices []string) {
		t.Helper()
		got := cachedNvidiaRun(context.Background(), nvidia, p, now)
		if got.state != state || !reflect.DeepEqual(got.cards, []gpu.NvidiaCard{{UUID: uuid}}) || !reflect.DeepEqual(got.devices, devices) {
			t.Fatalf("%s: %+v", step, got)
		}
	}
	first := []string{"nvidia.com/gpu=all", "nvidia.com/gpu=0"}
	check("served", probes("GPU-a", nil, first, nil), gpu.NvidiaReady, "GPU-a", first)
	clock = clock.Add(time.Second)
	check("cached", probes("GPU-b", nil, []string{"nvidia.com/gpu=1"}, nil), gpu.NvidiaReady, "GPU-a", first)
	clock = clock.Add(61 * time.Second)
	check("kept", probes("GPU-c", nil, nil, errors.New("EOF")), gpu.NvidiaReady, "GPU-a", first)
	clock = clock.Add(61 * time.Second)
	other := []string{"docker.com/gpu=webgpu"}
	check("dropped", probes("GPU-d", nil, other, nil), gpu.NvidiaNotConfigured, "GPU-d", other)
}

func TestCachedNvidiaState(t *testing.T) {
	resetNvidiaCache(t, 0)

	calls := 0
	probes := gpu.Probes{
		LookPath: func(string) (string, error) { calls++; return "", errors.New("none") },
	}
	h := gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}}
	clock := time.Unix(1000, 0)
	now := func() time.Time { return clock }

	if got := cachedNvidiaState(context.Background(), h, probes, now); got != gpu.NvidiaNoDriver {
		t.Fatalf("state = %q", got)
	}
	first := calls
	clock = clock.Add(4 * time.Second)
	cachedNvidiaState(context.Background(), h, probes, now)
	if calls != first {
		t.Fatalf("probes ran again within 5 s: %d calls, want %d", calls, first)
	}
	clock = clock.Add(2 * time.Second)
	cachedNvidiaState(context.Background(), h, probes, now)
	if calls != 2*first {
		t.Fatalf("probes did not run again after 5 s: %d calls, want %d", calls, 2*first)
	}
}

// resetNvidiaCache empties the cache and sets the probe deadline (0: keep it); both come back after.
func resetNvidiaCache(t *testing.T, deadline time.Duration) {
	t.Helper()
	old := nvidiaProbeDeadline
	if deadline > 0 {
		nvidiaProbeDeadline = deadline
	}
	clear := func() {
		nvidiaCache.Lock()
		nvidiaCache.set, nvidiaCache.flight, nvidiaCache.running, nvidiaCache.state, nvidiaCache.kept = false, nil, false, "", false
		nvidiaCache.Unlock()
	}
	clear()
	t.Cleanup(func() {
		// a released probe goroutine of this test must not clear the marker of the next test's probe
		for i := 0; i < 200; i++ {
			nvidiaCache.Lock()
			running := nvidiaCache.running
			nvidiaCache.Unlock()
			if !running {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		nvidiaProbeDeadline = old
		clear()
	})
}

// waitProbeReturned waits for the abandoned probe goroutine to have returned (its marker cleared).
func waitProbeReturned(t *testing.T) {
	t.Helper()
	for i := 0; ; i++ {
		nvidiaCache.Lock()
		running := nvidiaCache.running
		nvidiaCache.Unlock()
		if !running {
			return
		}
		if i > 200 {
			t.Fatal("the marker was never cleared")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func hangingProbes(release <-chan struct{}, calls *atomic.Int32, smi string) gpu.Probes {
	return gpu.Probes{
		LookPath: func(f string) (string, error) {
			if f == "nvidia-smi" {
				calls.Add(1)
			}
			return "", nil
		},
		SMI: func(context.Context) ([]gpu.NvidiaCard, error) { <-release; return nil, errors.New(smi) },
	}
}

func TestCachedNvidiaStateAHungProbeTimesOut(t *testing.T) {
	resetNvidiaCache(t, 50*time.Millisecond)
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	p := hangingProbes(release, &calls, "never")

	start := time.Now()
	if got := cachedNvidiaState(context.Background(), gpu.Host{}, p, time.Now); got != gpu.NvidiaNoDriver {
		t.Fatalf("state = %q, want no_driver", got)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("did not return at the deadline")
	}
	n := calls.Load()
	if got := cachedNvidiaState(context.Background(), gpu.Host{}, p, time.Now); got != gpu.NvidiaNoDriver || calls.Load() != n {
		t.Fatalf("second call: state %q, probes %d->%d: want the cache, no probe", got, n, calls.Load())
	}
}

func TestCachedNvidiaStateAWedgedProbeIsNotStartedAgain(t *testing.T) {
	resetNvidiaCache(t, 30*time.Millisecond)
	release := make(chan struct{})
	var calls atomic.Int32
	p := hangingProbes(release, &calls, "never")
	var offset atomic.Int64
	now := func() time.Time { return time.Unix(1000, 0).Add(time.Duration(offset.Load())) }

	if got := cachedNvidiaState(context.Background(), gpu.Host{}, p, now); got != gpu.NvidiaNoDriver {
		t.Fatalf("state = %q", got)
	}
	for i := 0; i < 5; i++ {
		offset.Add(int64(6 * time.Second)) // past a cache expiry each time
		if got := cachedNvidiaState(context.Background(), gpu.Host{}, p, now); got != gpu.NvidiaNoDriver {
			t.Fatalf("call %d: state = %q", i, got)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("the stuck probe was started again: %d probes", calls.Load())
	}

	close(release) // the stuck probe returns, clears the marker
	waitProbeReturned(t)
	offset.Add(int64(6 * time.Second))
	cachedNvidiaState(context.Background(), gpu.Host{}, p, now)
	if calls.Load() != 2 {
		t.Fatalf("a stale read after the probe returned must probe again: %d probes", calls.Load())
	}
}

func TestCachedNvidiaStateTimeoutWithNoNvidiaIsNone(t *testing.T) {
	resetNvidiaCache(t, 30*time.Millisecond)
	release := make(chan struct{})
	defer close(release)
	var p gpu.Probes
	// LookPath itself hangs on the first call only; the fallback must still answer
	var first atomic.Bool
	p.LookPath = func(string) (string, error) {
		if first.CompareAndSwap(false, true) {
			<-release
		}
		return "", errors.New("none")
	}
	if got := cachedNvidiaState(context.Background(), gpu.Host{}, p, time.Now); got != gpu.NvidiaNone {
		t.Fatalf("state = %q, want none", got)
	}
}

// The deadline path must call nothing that can block: every LookPath call hangs, still the answer comes.
func TestCachedNvidiaStateDeadlinePathCallsNothingThatBlocks(t *testing.T) {
	for name, tc := range map[string]struct {
		host gpu.Host
		want string
	}{
		"no card":     {gpu.Host{}, gpu.NvidiaNone},
		"nvidia card": {gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}}, gpu.NvidiaNoDriver},
	} {
		t.Run(name, func(t *testing.T) {
			resetNvidiaCache(t, 30*time.Millisecond)
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			p := gpu.Probes{LookPath: func(string) (string, error) { <-release; return "", errors.New("none") }}
			got := make(chan string, 1)
			go func() { got <- cachedNvidiaState(context.Background(), tc.host, p, time.Now) }()
			select {
			case s := <-got:
				if s != tc.want {
					t.Fatalf("state = %q, want %q", s, tc.want)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("cachedNvidiaState blocked on a stuck LookPath")
			}
		})
	}
}

// nvidia-smi and Docker's Info, each at its own limit, still answer before the overall deadline.
func TestNvidiaProbeTimeoutsFitTheDeadline(t *testing.T) {
	if nvidiaSMITimeout+dockerInfoTimeout >= nvidiaProbeDeadline {
		t.Fatalf("%s + %s does not fit in %s", nvidiaSMITimeout, dockerInfoTimeout, nvidiaProbeDeadline)
	}
}

// At the deadline the answer is what the probe had learned: a Docker too slow to read is not a
// dead driver once nvidia-smi answered.
func TestCachedNvidiaStateDeadlineAnswer(t *testing.T) {
	nvidia := gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}}
	for name, tc := range map[string]struct {
		host    gpu.Host
		hangSMI bool // else Docker hangs
		want    string
	}{
		"Docker too slow after nvidia-smi answered": {nvidia, false, gpu.NvidiaNotConfigured},
		"no card, Docker too slow":                  {gpu.Host{}, false, gpu.NvidiaNotConfigured},
		"nvidia-smi too slow":                       {nvidia, true, gpu.NvidiaNoDriver},
		"no card, nvidia-smi found, too slow":       {gpu.Host{}, true, gpu.NvidiaNoDriver},
	} {
		t.Run(name, func(t *testing.T) {
			resetNvidiaCache(t, 200*time.Millisecond) // every row hangs; the steps before the hang have time to record
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			p := gpu.Probes{
				LookPath: func(string) (string, error) { return "/usr/bin/x", nil },
				SMI: func(context.Context) ([]gpu.NvidiaCard, error) {
					if tc.hangSMI {
						<-release
					}
					return nil, nil
				},
				Docker: func(context.Context) ([]string, []string, error) {
					<-release
					return []string{"nvidia"}, nil, nil
				},
			}
			if got := cachedNvidiaState(context.Background(), tc.host, p, time.Now); got != tc.want {
				t.Fatalf("state = %q, want %q", got, tc.want)
			}
		})
	}
	// nvidia-smi not found and no card: none (the lookup itself hung, see TestCachedNvidiaStateTimeoutWithNoNvidiaIsNone)
	if got := deadlineAnswer(gpu.Host{}, smiMissing); got != gpu.NvidiaNone {
		t.Fatalf("no nvidia-smi, no card: %q", got)
	}
}

// readyProbes answer ready; smi, info and hang change one step.
func readyProbes(smi error, runtimes []string, info error, hang <-chan struct{}) gpu.Probes {
	return gpu.Probes{
		LookPath: func(string) (string, error) { return "/usr/bin/x", nil },
		SMI:      func(context.Context) ([]gpu.NvidiaCard, error) { return nil, smi },
		Docker: func(context.Context) ([]string, []string, error) {
			if hang != nil {
				<-hang
			}
			return runtimes, nil, info
		},
	}
}

// A run that could not read the host keeps a previous answered ready, for one period only; a real
// answer replaces it, and an answered ready makes the grace available again.
func TestCachedNvidiaStateKeepsReadyOverAProbeThatCouldNotAnswer(t *testing.T) {
	logger.LogInitConsoleOnly()
	nvidia := gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}}
	// one probe run each: ready, runc (answered, no runtime), smiFail (exit status), smiTimeout
	// (nvidia-smi killed by its timeout), info (Info error), deadline (Docker hangs past the deadline)
	type step struct{ run, want string }
	R, NC, ND := gpu.NvidiaReady, gpu.NvidiaNotConfigured, gpu.NvidiaNoDriver
	for name, steps := range map[string][]step{
		"ready, then nvidia-smi fails":       {{"ready", R}, {"smiFail", ND}},
		"ready, then no runtime":             {{"ready", R}, {"runc", NC}},
		"never ready, then a deadline":       {{"runc", NC}, {"deadline", NC}},
		"never ready, then Info fails":       {{"runc", NC}, {"info", NC}},
		"nvidia-smi timeout twice":           {{"ready", R}, {"smiTimeout", R}, {"smiTimeout", ND}},
		"deadline twice":                     {{"ready", R}, {"deadline", R}, {"deadline", NC}},
		"Info fails twice":                   {{"ready", R}, {"info", R}, {"info", NC}},
		"an answered ready renews the grace": {{"ready", R}, {"smiTimeout", R}, {"ready", R}, {"smiTimeout", R}},
	} {
		t.Run(name, func(t *testing.T) {
			resetNvidiaCache(t, 0)
			clock := time.Unix(1000, 0)
			now := func() time.Time { return clock }
			for i, st := range steps {
				var hang chan struct{}
				var p gpu.Probes
				nvidiaProbeDeadline = 5 * time.Second // only the deadline step may reach it
				switch st.run {
				case "ready":
					p = readyProbes(nil, []string{"nvidia"}, nil, nil)
				case "runc":
					p = readyProbes(nil, []string{"runc"}, nil, nil)
				case "smiFail":
					p = readyProbes(errors.New("exit status 9"), nil, nil, nil)
				case "smiTimeout":
					p = readyProbes(context.DeadlineExceeded, nil, nil, nil)
				case "info":
					p = readyProbes(nil, nil, errors.New("EOF"), nil)
				case "deadline":
					hang = make(chan struct{})
					nvidiaProbeDeadline = 30 * time.Millisecond
					p = readyProbes(nil, []string{"nvidia"}, nil, hang)
				}
				got := cachedNvidiaState(context.Background(), nvidia, p, now)
				if hang != nil {
					close(hang)
					waitProbeReturned(t)
				}
				if got != st.want {
					t.Fatalf("step %d (%s): state = %q, want %q", i, st.run, got, st.want)
				}
				clock = clock.Add(61 * time.Second) // past any cache
			}
		})
	}
}

// A ready kept at the deadline of a probe that stays stuck lasts one period there too: the stale
// reads that repeat the stuck answer switch to the deadline's own answer, and start no probe.
func TestCachedNvidiaStateAStuckProbeDoesNotKeepReady(t *testing.T) {
	logger.LogInitConsoleOnly()
	nvidia := gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}}
	for name, tc := range map[string]struct {
		hangSMI bool // else Docker hangs, after nvidia-smi answered
		want    string
	}{
		"nvidia-smi stuck": {true, gpu.NvidiaNoDriver},
		"Docker stuck":     {false, gpu.NvidiaNotConfigured},
	} {
		t.Run(name, func(t *testing.T) {
			resetNvidiaCache(t, 30*time.Millisecond)
			release := make(chan struct{})
			var offset atomic.Int64
			now := func() time.Time { return time.Unix(1000, 0).Add(time.Duration(offset.Load())) }
			stale := func() { offset.Add(int64(61 * time.Second)) }

			if got := cachedNvidiaState(context.Background(), nvidia, readyProbes(nil, []string{"nvidia"}, nil, nil), now); got != gpu.NvidiaReady {
				t.Fatalf("first answer %q", got)
			}
			stale()
			var probes atomic.Int32
			p := readyProbes(nil, []string{"nvidia"}, nil, release)
			if tc.hangSMI {
				p.SMI = func(context.Context) ([]gpu.NvidiaCard, error) { <-release; return nil, nil }
			}
			look := p.LookPath
			p.LookPath = func(f string) (string, error) {
				if f == "nvidia-smi" {
					probes.Add(1)
				}
				return look(f)
			}
			if got := cachedNvidiaState(context.Background(), nvidia, p, now); got != gpu.NvidiaReady {
				t.Fatalf("at the deadline: %q, want ready kept", got)
			}
			for i := 0; i < 3; i++ {
				stale()
				if got := cachedNvidiaState(context.Background(), nvidia, p, now); got != tc.want {
					t.Fatalf("stale read %d while stuck: %q, want %q", i, got, tc.want)
				}
			}
			if probes.Load() != 1 {
				t.Fatalf("%d probes while stuck, want 1", probes.Load())
			}
			close(release)
			waitProbeReturned(t)
			stale()
			cachedNvidiaState(context.Background(), nvidia, p, now)
			if probes.Load() != 2 {
				t.Fatalf("not probed again once the stuck probe returned: %d probes", probes.Load())
			}
		})
	}
}

// An nvidia-smi killed by its own timeout (under the overall deadline) is asked again after a
// minute, not on every read; one that exits with an error after the usual 5 s.
func TestCachedNvidiaStateAHungNvidiaSMIIsAskedOnceAMinute(t *testing.T) {
	logger.LogInitConsoleOnly()
	nvidia := gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}}
	for name, tc := range map[string]struct {
		smi       error
		before    bool // the previous answer was ready
		want      string
		keptUntil time.Duration
	}{
		"nvidia-smi timeout":               {context.DeadlineExceeded, false, gpu.NvidiaNoDriver, 60 * time.Second},
		"nvidia-smi exits 1":               {errors.New("exit status 1"), false, gpu.NvidiaNoDriver, 5 * time.Second},
		"ready, then a nvidia-smi timeout": {context.DeadlineExceeded, true, gpu.NvidiaReady, 60 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			resetNvidiaCache(t, 0)
			var offset time.Duration
			now := func() time.Time { return time.Unix(1000, 0).Add(offset) }
			probes := 0
			p := readyProbes(tc.smi, []string{"nvidia"}, nil, nil)
			smi := p.SMI
			p.SMI = func(ctx context.Context) ([]gpu.NvidiaCard, error) { probes++; return smi(ctx) }
			if tc.before {
				cachedNvidiaState(context.Background(), nvidia, readyProbes(nil, []string{"nvidia"}, nil, nil), now)
				offset += 5 * time.Second // past the ready answer's cache
			}
			start := offset
			for ; offset-start < tc.keptUntil; offset += 5 * time.Second {
				if got := cachedNvidiaState(context.Background(), nvidia, p, now); got != tc.want {
					t.Fatalf("at +%s: state = %q, want %q", offset-start, got, tc.want)
				}
			}
			if probes != 1 {
				t.Fatalf("%d probes within %s, want 1", probes, tc.keptUntil)
			}
			cachedNvidiaState(context.Background(), nvidia, p, now)
			if probes != 2 {
				t.Fatalf("not asked again at +%s: %d probes", offset-start, probes)
			}
		})
	}
}

func TestCachedNvidiaStateConcurrentCallersShareOneProbe(t *testing.T) {
	resetNvidiaCache(t, 5*time.Second)
	release := make(chan struct{})
	var calls atomic.Int32
	p := hangingProbes(release, &calls, "slow")
	var wg sync.WaitGroup
	got := make([]string, 10)
	for i := range got {
		wg.Add(1)
		go func() { defer wg.Done(); got[i] = cachedNvidiaState(context.Background(), gpu.Host{}, p, time.Now) }()
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	// LookPath("nvidia-smi") runs once per NvidiaState: one probe, one call
	if calls.Load() != 1 {
		t.Fatalf("probes ran %d times, want 1", calls.Load())
	}
	for _, g := range got {
		if g != gpu.NvidiaNoDriver {
			t.Fatalf("states %v", got)
		}
	}
}

func TestCachedNvidiaStateALateProbeDoesNotOverwrite(t *testing.T) {
	resetNvidiaCache(t, 30*time.Millisecond)
	release := make(chan struct{})
	var calls atomic.Int32
	p := hangingProbes(release, &calls, "late")
	if got := cachedNvidiaState(context.Background(), gpu.Host{}, p, time.Now); got != gpu.NvidiaNoDriver {
		t.Fatalf("state = %q", got)
	}
	// a ready answer lands in the cache, then the abandoned probe finishes with its own late one
	nvidiaCache.Lock()
	nvidiaCache.state, nvidiaCache.at = gpu.NvidiaReady, time.Now()
	nvidiaCache.Unlock()
	close(release)
	waitProbeReturned(t)
	if got := cachedNvidiaState(context.Background(), gpu.Host{}, p, time.Now); got != gpu.NvidiaReady {
		t.Fatalf("the late probe overwrote the cache: %q", got)
	}
}

func TestNoProbeWithoutIntent(t *testing.T) {
	old := nvidiaProbes
	t.Cleanup(func() { nvidiaProbes = old })
	nvidiaProbes = func() gpu.Probes {
		t.Fatal("no NVIDIA probe may run for an app without the intent")
		return gpu.Probes{}
	}
	app := &ComposeApp{Name: "plain", Services: types.Services{"a": gpuSvc(false, nil)}}
	if got := app.forCompose(); got != (*codegen.ComposeApp)(app) {
		t.Fatal("the project handed to compose must be the app itself")
	}
}

// appOnDisk writes a one-service compose file and loads it back, as Start and Restart do.
func appOnDisk(t *testing.T, gpuIntent bool) *ComposeApp {
	t.Helper()
	y := `name: web
services:
  web:
    image: alpine
`
	if gpuIntent {
		y += `    x-casaos:
      gpu: true
`
	}
	f := filepath.Join(t.TempDir(), "docker-compose.yml")
	if err := os.WriteFile(f, []byte(y), 0o600); err != nil {
		t.Fatal(err)
	}
	app, err := LoadComposeAppFromConfigFile("web", f)
	if err != nil {
		t.Fatal(err)
	}
	app.ComposeFiles = []string{f}
	return app
}

func TestStartGPUAppGoesThroughCreate(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, oneRenderNode)

	compose := &fakeCompose{}
	handled, err := appOnDisk(t, true).throughCreate(context.Background(), compose, false)
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if compose.created == nil || compose.created.Services["web"].Devices[0].Source != gpu.DevDRI {
		t.Fatal("Create must run with /dev/dri")
	}
	if !reflect.DeepEqual(compose.calls, []string{"create", "start"}) {
		t.Fatalf("calls: %v", compose.calls)
	}
}

func TestStartPlainAppDoesNotCreate(t *testing.T) {
	compose := &fakeCompose{}
	handled, err := appOnDisk(t, false).throughCreate(context.Background(), compose, false)
	if err != nil || handled || len(compose.calls) != 0 {
		t.Fatalf("handled=%v err=%v calls=%v", handled, err, compose.calls)
	}
}

func TestRestartGPUAppStopsThenCreates(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, oneRenderNode)

	compose := &fakeCompose{}
	handled, err := appOnDisk(t, true).throughCreate(context.Background(), compose, true)
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if compose.created.Services["web"].Devices[0].Source != gpu.DevDRI {
		t.Fatal("Create must run with /dev/dri")
	}
	if !reflect.DeepEqual(compose.calls, []string{"stop", "create", "start"}) {
		t.Fatalf("calls: %v", compose.calls)
	}
}

func TestRestartPlainAppDoesNotStopOrCreate(t *testing.T) {
	compose := &fakeCompose{}
	handled, err := appOnDisk(t, false).throughCreate(context.Background(), compose, true)
	if err != nil || handled || len(compose.calls) != 0 {
		t.Fatalf("handled=%v err=%v calls=%v", handled, err, compose.calls)
	}
}

func TestThroughCreateReloadsEveryComposeFile(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, oneRenderNode)

	dir := t.TempDir()
	main := filepath.Join(dir, "docker-compose.yml")
	override := filepath.Join(dir, "docker-compose.override.yml")
	if err := os.WriteFile(main, []byte(`name: web
services:
  web:
    image: alpine
    x-casaos:
      gpu: true
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(override, []byte(`services:
  web:
    environment:
      DEBUG: "1"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	app, err := LoadComposeAppFromConfigFile("web", main+","+override)
	if err != nil {
		t.Fatal(err)
	}

	compose := &fakeCompose{}
	if _, err := app.throughCreate(context.Background(), compose, false); err != nil {
		t.Fatal(err)
	}
	web := compose.created.Services["web"]
	if v := web.Environment["DEBUG"]; v == nil || *v != "1" {
		t.Fatal("the override must reach Create")
	}
	if len(web.Devices) != 1 || web.Devices[0].Source != gpu.DevDRI {
		t.Fatal("Create must run with /dev/dri")
	}
}

// A plain Start reports a start that did not confirm, a plain Restart does not wait for one:
// the re-create path answers as each of them would.
func TestThroughCreateUnconfirmedStart(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, oneRenderNode)

	handled, err := appOnDisk(t, true).throughCreate(context.Background(), &fakeCompose{startBlocks: true}, false)
	if !handled || !errors.Is(err, errUpNotConfirmed) {
		t.Fatalf("Start: handled=%v err=%v, want the unconfirmed start reported", handled, err)
	}
	handled, err = appOnDisk(t, true).throughCreate(context.Background(), &fakeCompose{startBlocks: true}, true)
	if !handled || err != nil {
		t.Fatalf("Restart: handled=%v err=%v, want success", handled, err)
	}
}

// A re-create that failed before compose created the containers falls back to the plain
// Start/Restart (handled false, no error): the switch must never keep an app from starting.
func TestThroughCreateFallsBackBeforeTheContainersExist(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, oneRenderNode)

	unreadable := appOnDisk(t, true)
	unreadable.ComposeFiles = []string{filepath.Join(t.TempDir(), "gone.yml")}
	noFile := appOnDisk(t, true)
	noFile.ComposeFiles = nil

	for name, tc := range map[string]struct {
		app       *ComposeApp
		compose   *fakeCompose
		stopFirst bool
		calls     []string
	}{
		"start, create fails":    {appOnDisk(t, true), &fakeCompose{createErr: errors.New("pull: offline")}, false, []string{"create"}},
		"restart, create fails":  {appOnDisk(t, true), &fakeCompose{createErr: errors.New("pull: offline")}, true, []string{"stop", "create"}},
		"start, file unreadable": {unreadable, &fakeCompose{}, false, nil},
		"restart, no file":       {noFile, &fakeCompose{}, true, nil},
	} {
		handled, err := tc.app.throughCreate(context.Background(), tc.compose, tc.stopFirst)
		if handled || err != nil {
			t.Errorf("%s: handled=%v err=%v, want the plain path", name, handled, err)
		}
		if !slices.Equal(tc.compose.calls, tc.calls) {
			t.Errorf("%s: calls %v, want %v", name, tc.compose.calls, tc.calls)
		}
	}
}

// Once the containers are created from the new definition, a failed start is the app's own
// failure: no second start behind it.
func TestThroughCreateReportsAFailedStartAfterCreate(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, oneRenderNode)

	failed := errors.New("container exited (1)")
	compose := &fakeCompose{startErr: failed}
	handled, err := appOnDisk(t, true).throughCreate(context.Background(), compose, false)
	if !handled || !errors.Is(err, failed) {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if len(compose.creates) != 1 {
		t.Fatalf("no NVIDIA request of ours: no second attempt, calls %v", compose.calls)
	}

	// on a ready host the failure is not cured by dropping the request: still reported, after one retry
	stubDetectGPU(t, readyWithNode)
	compose = &fakeCompose{startErr: failed}
	handled, err = appOnDisk(t, true).throughCreate(context.Background(), compose, false)
	if !handled || !errors.Is(err, failed) || !slices.Equal(compose.calls, []string{"create", "start", "create", "start"}) {
		t.Fatalf("handled=%v err=%v calls=%v", handled, err, compose.calls)
	}
}

// A Restart "to use the card" on a host whose `ready` was wrong ends with the app started
// without the card, reported as a success.
func TestThroughCreateCuredByDroppingTheNvidiaRequest(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, readyWithNode)

	compose := &fakeCompose{startErrs: []error{errors.New("no known GPU vendor")}}
	handled, err := appOnDisk(t, true).throughCreate(context.Background(), compose, true)
	if !handled || err != nil || !slices.Equal(compose.calls, []string{"stop", "create", "start", "create", "start"}) {
		t.Fatalf("handled=%v err=%v calls=%v", handled, err, compose.calls)
	}

	// the retry's Create failing is reported, not taken for a re-create that never reached the
	// containers: the first Create made them
	broken := errors.New("create refused")
	compose = &fakeCompose{startErrs: []error{errors.New("no known GPU vendor")}, createErrs: []error{nil, broken}}
	handled, err = appOnDisk(t, true).throughCreate(context.Background(), compose, false)
	if !handled || !errors.Is(err, broken) {
		t.Fatalf("handled=%v err=%v calls=%v", handled, err, compose.calls)
	}
}

func TestGPUState(t *testing.T) {
	withDRI := func(running bool) *dockertypes.ContainerJSON {
		return &dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
			State: &dockertypes.ContainerState{Running: running},
			HostConfig: &container.HostConfig{
				Resources: container.Resources{Devices: []container.DeviceMapping{{PathOnHost: "/dev/dri"}}},
			},
		}}
	}
	dri, stopped := withDRI(true), withDRI(false)
	plain := &dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
		State: &dockertypes.ContainerState{Running: true}, HostConfig: &container.HostConfig{},
	}}
	withRequest := func(running bool, caps ...[]string) *dockertypes.ContainerJSON {
		return &dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
			State:      &dockertypes.ContainerState{Running: running},
			HostConfig: &container.HostConfig{Resources: container.Resources{DeviceRequests: []container.DeviceRequest{{Capabilities: caps}}}},
		}}
	}
	withCDI := func(running bool, ids ...string) *dockertypes.ContainerJSON {
		c := withDRI(running)
		c.HostConfig.DeviceRequests = []container.DeviceRequest{{Driver: "cdi", DeviceIDs: ids}}
		return c
	}
	nvidia := gpu.Host{NVIDIA: gpu.NvidiaReady}
	intelReady := nvidiaHost(gpu.NvidiaReady, 1)
	nvidiaOnly := gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}, NVIDIA: gpu.NvidiaReady}

	for name, tc := range map[string]struct {
		wanted bool
		host   gpu.Host
		c      *dockertypes.ContainerJSON
		want   string
		asks   bool // the file asks NVIDIA itself
	}{
		"does not ask":                       {false, hostWith(1), dri, "off", false},
		"container has /dev/dri":             {true, hostWith(1), dri, "active", false},
		"has it though the host lost it":     {true, gpu.Host{}, dri, "active", false},
		"asks, no container, host usable":    {true, hostWith(1), nil, "pending", false},
		"asks, container without the device": {true, hostWith(1), plain, "pending", false},
		"asks, no host-config at all":        {true, hostWith(1), &dockertypes.ContainerJSON{}, "pending", false},
		"asks, host cannot serve":            {true, gpu.Host{}, nil, "unavailable", false},
		"device but not running, usable":     {true, hostWith(1), stopped, "pending", false},
		"device but not running, host lost":  {true, gpu.Host{}, stopped, "unavailable", false},
		"running with a gpu request":         {true, nvidia, withRequest(true, []string{"gpu"}), "active", false},
		"gpu request among other lists":      {true, nvidia, withRequest(true, []string{"tpu"}, []string{"utility", "gpu"}), "active", false},
		"gpu request but not running":        {true, nvidia, withRequest(false, []string{"gpu"}), "pending", false},
		"request for another capability":     {true, nvidia, withRequest(true, []string{"tpu"}), "pending", false},
		"request without capabilities":       {true, nvidia, withRequest(true), "pending", false},
		"device, no state at all":            {true, hostWith(1), &dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{HostConfig: dri.HostConfig}}, "pending", false},
		// NVIDIA ready: a restart would add the card to a container that has only /dev/dri
		"/dev/dri only, NVIDIA ready":         {true, intelReady, dri, "pending", false},
		"/dev/dri and the request, ready":     {true, intelReady, withRequest(true, []string{"gpu"}), "active", false},
		"/dev/dri only, NVIDIA not ready":     {true, nvidiaHost(gpu.NvidiaNoToolkit, 1), dri, "active", false},
		"asks NVIDIA itself, runs":            {true, nvidiaOnly, plain, "active", true},
		"asks NVIDIA itself, /dev/dri, ready": {true, intelReady, dri, "active", true},
		"asks NVIDIA itself, stopped":         {true, nvidiaOnly, stopped, "pending", true},
		"does not ask, runs with a request":   {false, nvidia, withRequest(true, []string{"gpu"}), "off", false},
		// the CDI form: a device request of driver cdi (with /dev/dri here: Intel and NVIDIA)
		"/dev/dri and the CDI device, ready":    {true, cdiHost(hostWith(1)), withCDI(true, "nvidia.com/gpu=all"), "active", false},
		"CDI device of one card, ready":         {true, cdiHost(hostWith(1)), withCDI(true, "other.com/x=1", "nvidia.com/gpu=0"), "active", false},
		"CDI device of another brand, ready":    {true, cdiHost(hostWith(1)), withCDI(true, "amd.com/gpu=all"), "pending", false},
		"CDI device of another nvidia kind":     {true, cdiHost(hostWith(1)), withCDI(true, "nvidia.com/gpux=0"), "pending", false},
		"the CDI device, not running":           {true, cdiHost(hostWith(1)), withCDI(false, "nvidia.com/gpu=all"), "pending", false},
		"/dev/dri only, ready through CDI":      {true, cdiHost(hostWith(1)), dri, "pending", false},
		"another brand's CDI, NVIDIA not ready": {true, hostWith(1), withCDI(true, "amd.com/gpu=all"), "active", false},
	} {
		if got := gpuState(tc.wanted, tc.asks, "", tc.host, tc.c); got != tc.want {
			t.Errorf("%s: gpuState = %q, want %q", name, got, tc.want)
		}
	}
}

func TestGPUServiceStatesListsEveryService(t *testing.T) {
	old := GPUInspectServices
	t.Cleanup(func() { GPUInspectServices = old })
	GPUInspectServices = func(context.Context, *ComposeApp) (map[string][]dockertypes.ContainerJSON, error) {
		dri := func(running bool) dockertypes.ContainerJSON {
			return dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
				State: &dockertypes.ContainerState{Running: running},
				HostConfig: &container.HostConfig{
					Resources: container.Resources{Devices: []container.DeviceMapping{{PathOnHost: "/dev/dri"}}},
				},
			}}
		}
		// several containers: active as soon as a running one has the device
		return map[string][]dockertypes.ContainerJSON{"gpu": {dri(false), dri(true)}, "later": {dri(false)}}, nil
	}
	app := &ComposeApp{Services: types.Services{"gpu": gpuSvc(true, nil), "later": gpuSvc(true, nil), "plain": gpuSvc(false, nil)}}

	got := GPUServiceStates(context.Background(), app, hostWith(1))
	if want := map[string]string{"gpu": "active", "later": "pending", "plain": "off"}; !reflect.DeepEqual(got, want) {
		t.Errorf("states = %v, want %v", got, want)
	}

	GPUInspectServices = func(context.Context, *ComposeApp) (map[string][]dockertypes.ContainerJSON, error) {
		t.Fatal("Docker must not be asked for an app that does not ask for the GPU")
		return nil, nil
	}
	GPUServiceStates(context.Background(), &ComposeApp{Services: types.Services{"p": gpuSvc(false, nil)}}, hostWith(1))
}

// GPUServiceStates tells gpuState which services ask NVIDIA themselves: on an NVIDIA-only host a
// hand-written `runtime: nvidia` has neither /dev/dri nor a device request, and runs with the card.
func TestGPUServiceStatesAServiceAskingNvidiaItself(t *testing.T) {
	old := GPUInspectServices
	t.Cleanup(func() { GPUInspectServices = old })
	GPUInspectServices = func(context.Context, *ComposeApp) (map[string][]dockertypes.ContainerJSON, error) {
		running := dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
			State: &dockertypes.ContainerState{Running: true}, HostConfig: &container.HostConfig{},
		}}
		return map[string][]dockertypes.ContainerJSON{"own": {running}, "ours": {running}}, nil
	}
	app := &ComposeApp{Services: types.Services{
		"own":  gpuSvc(true, func(s *types.ServiceConfig) { s.Runtime = "nvidia" }),
		"ours": gpuSvc(true, nil),
	}}
	host := gpu.Host{Cards: []gpu.Card{{Vendor: "nvidia"}}, NVIDIA: gpu.NvidiaReady}
	if got, want := GPUServiceStates(context.Background(), app, host), map[string]string{"own": "active", "ours": "pending"}; !reflect.DeepEqual(got, want) {
		t.Errorf("states = %v, want %v", got, want)
	}
}

func TestGPUServiceStatesSurvivesADockerError(t *testing.T) {
	logger.LogInitConsoleOnly()
	old := GPUInspectServices
	t.Cleanup(func() { GPUInspectServices = old })
	GPUInspectServices = func(context.Context, *ComposeApp) (map[string][]dockertypes.ContainerJSON, error) {
		return nil, errors.New("docker is down")
	}
	app := &ComposeApp{Services: types.Services{"gpu": gpuSvc(true, nil), "plain": gpuSvc(false, nil)}}

	if got, want := GPUServiceStates(context.Background(), app, hostWith(1)), map[string]string{"gpu": "pending", "plain": "off"}; !reflect.DeepEqual(got, want) {
		t.Errorf("usable host: %v, want %v", got, want)
	}
	if got := GPUServiceStates(context.Background(), app, gpu.Host{}); got["gpu"] != "unavailable" {
		t.Errorf("unusable host: %v", got)
	}
}

// A file that maps a node under /dev/dri by hand and does not ask for the GPU reads `manual` when
// a container runs; the same file without a running container, or without such a device, reads off.
func TestGPUServiceStatesManualDevice(t *testing.T) {
	old := GPUInspectManual
	t.Cleanup(func() { GPUInspectManual = old })
	run := func(running bool, devices ...string) dockertypes.ContainerJSON {
		hc := &container.HostConfig{}
		for _, d := range devices {
			hc.Devices = append(hc.Devices, container.DeviceMapping{PathOnHost: d})
		}
		return dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
			State: &dockertypes.ContainerState{Running: running}, HostConfig: hc,
		}}
	}
	GPUInspectManual = func(context.Context, *ComposeApp) map[string][]dockertypes.ContainerJSON {
		return map[string][]dockertypes.ContainerJSON{
			"hand": {run(true, "/dev/dri/renderD128")}, "stopped": {run(false, "/dev/dri")}, "other": {run(true, "/dev/video0")},
			// the file says it, the daemon did not apply it (the node was missing at the start)
			"dropped": {run(true)},
		}
	}
	withDev := func(src string) types.ServiceConfig {
		return gpuSvc(false, func(s *types.ServiceConfig) { s.Devices = []types.DeviceMapping{{Source: src, Target: src}} })
	}
	app := &ComposeApp{Services: types.Services{
		"hand": withDev("/dev/dri/renderD128"), "stopped": withDev("/dev/dri"), "other": withDev("/dev/video0"), "dropped": withDev("/dev/dri/renderD128"), "plain": gpuSvc(false, nil),
	}}
	got := GPUServiceStates(context.Background(), app, gpu.Host{})
	if want := map[string]string{"hand": "manual", "stopped": "off", "other": "off", "dropped": "off", "plain": "off"}; !reflect.DeepEqual(got, want) {
		t.Errorf("states = %v, want %v", got, want)
	}
	// "/dev/drivers" is not under /dev/dri
	if mapsDRI(withDev("/dev/drivers")) || !mapsDRI(withDev("/dev/dri")) || !mapsDRI(withDev("/dev/dri/card0")) {
		t.Error("mapsDRI must match /dev/dri and what is under it, nothing else")
	}
}

func TestGPUContainerIDsLeaveAManualServiceOut(t *testing.T) {
	app := &ComposeApp{Services: types.Services{
		"gpu": gpuSvc(true, nil),
		"hand": gpuSvc(false, func(s *types.ServiceConfig) {
			s.Devices = []types.DeviceMapping{{Source: "/dev/dri/renderD128", Target: "/dev/dri/renderD128"}}
		}),
	}}
	got := gpuContainerIDs(app, []api.ContainerSummary{{ID: "a", Service: "gpu"}, {ID: "b", Service: "hand"}})
	if want := map[string][]string{"gpu": {"a"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("ids = %v, want %v", got, want)
	}
}

var (
	cardA = gpu.NvidiaCard{Index: 0, UUID: "GPU-aaaa"}
	cardB = gpu.NvidiaCard{Index: 1, UUID: "GPU-bbbb"}
)

// cardHost is a ready NVIDIA-only host with two cards; devices is what Docker lists.
func cardHost(devices ...string) gpu.Host {
	return gpu.Host{
		Cards: []gpu.Card{{Vendor: "nvidia"}, {Vendor: "nvidia"}}, NVIDIA: gpu.NvidiaReady,
		NVIDIACards: []gpu.NvidiaCard{cardA, cardB}, NVIDIADevices: devices, NVIDIACDI: gpu.HasCDIAll(devices),
	}
}

func cardSvc(card any, mod func(*types.ServiceConfig)) types.ServiceConfig {
	return gpuSvc(true, func(s *types.ServiceConfig) {
		s.Extensions["x-casaos"] = map[string]interface{}{"gpu": true, "nvidia_card": card}
		if mod != nil {
			mod(s)
		}
	})
}

func cdiDevice(name string) types.DeviceMapping {
	return types.DeviceMapping{Source: name, Target: name, Permissions: "rwm"}
}

var (
	allListed   = []string{"nvidia.com/gpu=all", "nvidia.com/gpu=0", "nvidia.com/gpu=1", "nvidia.com/gpu=GPU-aaaa", "nvidia.com/gpu=GPU-bbbb"}
	cardByUUID  = cdiDevice("nvidia.com/gpu=GPU-bbbb")
	cardRequest = types.DeviceRequest{IDs: []string{"GPU-bbbb"}}
)

func TestWithGPUNvidiaCard(t *testing.T) {
	logger.LogInitConsoleOnly()
	dri := types.DeviceMapping{Source: "/dev/dri", Target: "/dev/dri", Permissions: "rwm"}
	mixed := cardHost(allListed...)
	mixed.Cards = append(mixed.Cards, gpu.Card{Vendor: "intel"})
	mixed.RenderNodes = hostWith(104).RenderNodes
	tests := []struct {
		name        string
		svc         types.ServiceConfig
		host        gpu.Host
		wantSame    bool
		wantDevices []types.DeviceMapping
		wantGroups  []string
		wantGpus    []types.DeviceRequest
	}{
		{name: "uuid listed", svc: cardSvc("GPU-bbbb", nil), host: cardHost(allListed...), wantDevices: []types.DeviceMapping{cardByUUID}},
		{name: "index only", svc: cardSvc("GPU-bbbb", nil), host: cardHost(allListed[:3]...), wantDevices: []types.DeviceMapping{cdiDevice("nvidia.com/gpu=1")}},
		{name: "all only (WSL2)", svc: cardSvc("GPU-bbbb", nil), host: cardHost(allListed[0]), wantSame: true},
		{name: "runtime only", svc: cardSvc("GPU-bbbb", nil), host: cardHost(), wantGpus: []types.DeviceRequest{cardRequest}},
		{name: "card not on the box", svc: cardSvc("GPU-zzzz", nil), host: cardHost(allListed...), wantSame: true},
		{name: "no intent", svc: gpuSvc(false, func(s *types.ServiceConfig) {
			s.Extensions["x-casaos"] = map[string]interface{}{"nvidia_card": "GPU-bbbb"}
		}), host: cardHost(allListed...), wantSame: true},
		{name: "file asks itself", svc: cardSvc("GPU-bbbb", func(s *types.ServiceConfig) {
			s.Devices = []types.DeviceMapping{cdiDevice("nvidia.com/gpu=0")}
		}), host: cardHost(allListed...), wantSame: true},
		{name: "mixed box", svc: cardSvc("GPU-bbbb", nil), host: mixed,
			wantDevices: []types.DeviceMapping{cardByUUID, dri}, wantGroups: []string{"104"}},
		{name: "empty choice", svc: cardSvc("", nil), host: cardHost(allListed...), wantDevices: []types.DeviceMapping{cdiAll}},
		{name: "not a string", svc: cardSvc(123, nil), host: cardHost(allListed...), wantDevices: []types.DeviceMapping{cdiAll}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			listed := slices.Clone(tc.host.NVIDIADevices) // the probe cache shares these slices
			got := withGPU(tc.svc, tc.host)
			if !slices.Equal(tc.host.NVIDIADevices, listed) || !slices.Equal(tc.host.NVIDIACards, []gpu.NvidiaCard{cardA, cardB}) {
				t.Error("the host's slices were written")
			}
			if tc.wantSame {
				if !reflect.DeepEqual(got, tc.svc) {
					t.Fatalf("service changed: %+v", got)
				}
				return
			}
			if !reflect.DeepEqual(got.Devices, tc.wantDevices) {
				t.Errorf("devices = %+v, want %+v", got.Devices, tc.wantDevices)
			}
			if !reflect.DeepEqual(got.Gpus, tc.wantGpus) {
				t.Errorf("gpus = %+v, want %+v", got.Gpus, tc.wantGpus)
			}
			if !slices.Equal(got.GroupAdd, tc.wantGroups) {
				t.Errorf("group_add = %v, want %v", got.GroupAdd, tc.wantGroups)
			}
		})
	}
}

func TestChosenCardRequestIsWhatTheLoaderMakes(t *testing.T) {
	logger.LogInitConsoleOnly()
	load := func(yaml string) types.ServiceConfig {
		f := filepath.Join(t.TempDir(), "docker-compose.yml")
		if err := os.WriteFile(f, []byte("name: web\nservices:\n  web:\n    image: alpine\n"+yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		app, err := LoadComposeAppFromConfigFile("web", f)
		if err != nil {
			t.Fatal(err)
		}
		return app.Services["web"]
	}

	written := load("    gpus:\n      - device_ids: [GPU-bbbb]\n").Gpus
	if derived := withGPU(cardSvc("GPU-bbbb", nil), cardHost()).Gpus; !reflect.DeepEqual(derived, written) {
		t.Errorf("derived %+v, a file gives %+v", derived, written)
	}
	devices := load("    devices:\n      - nvidia.com/gpu=GPU-bbbb\n").Devices
	if derived := withGPU(cardSvc("GPU-bbbb", nil), cardHost(allListed...)).Devices; !reflect.DeepEqual(derived, devices) {
		t.Errorf("derived %+v, a file gives %+v", derived, devices)
	}
}

func TestAddedNVIDIAForAChosenCard(t *testing.T) {
	logger.LogInitConsoleOnly()
	for name, host := range map[string]gpu.Host{"cdi": cardHost(allListed...), "runtime": cardHost()} {
		t.Run(name, func(t *testing.T) {
			a := &ComposeApp{Name: "app", Services: types.Services{"app": cardSvc("GPU-bbbb", nil)}}
			project := (*codegen.ComposeApp)(a.withGPU(host))
			if !a.addedNVIDIA(project) {
				t.Fatal("our request is not recognised")
			}
			again := a.withoutOurNVIDIA(context.Background(), project, host, errors.New("no such device"))
			if again == nil || len(again.Services["app"].Devices) != 0 || len(again.Services["app"].Gpus) != 0 {
				t.Fatalf("retry = %+v", again)
			}
		})
	}
}

func TestPodmanAppGetsNoChosenCard(t *testing.T) {
	podmanFiles(t, "app")
	old := detectGPU
	t.Cleanup(func() { detectGPU = old })
	detectGPU = func() gpu.Host { return cardHost(allListed...) }

	a := &ComposeApp{Name: "app", Services: types.Services{"app": cardSvc("GPU-bbbb", nil)}}
	if s := a.forCompose().Services["app"]; len(s.Devices) != 0 || len(s.Gpus) != 0 {
		t.Fatalf("Podman app given an NVIDIA request: %+v", s)
	}
}

func TestWithGPUNvidiaCardDoesNotMutate(t *testing.T) {
	devs := make([]types.DeviceMapping, 1, 8)
	devs[0] = types.DeviceMapping{Source: "/dev/x", Target: "/dev/x"}
	a := &ComposeApp{Services: types.Services{"app": cardSvc("GPU-bbbb", func(s *types.ServiceConfig) { s.Devices = devs })}}
	got := a.withGPU(cardHost(allListed...))
	if !reflect.DeepEqual(a.Services["app"].Devices, devs) || !reflect.DeepEqual(devs[:2][1], types.DeviceMapping{}) {
		t.Fatal("original service or its backing array written")
	}
	if len(got.Services["app"].Devices) != 2 {
		t.Fatalf("copy not derived: %+v", got.Services["app"])
	}
}

// runningWith is a running container with those device requests.
func runningWith(requests ...container.DeviceRequest) *dockertypes.ContainerJSON {
	return &dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
		State:      &dockertypes.ContainerState{Running: true},
		HostConfig: &container.HostConfig{Resources: container.Resources{DeviceRequests: requests}},
	}}
}

func cdiRequest(id string) container.DeviceRequest {
	return container.DeviceRequest{Driver: "cdi", DeviceIDs: []string{id}}
}

func TestGPUStateWithAChosenCard(t *testing.T) {
	gpuCaps := [][]string{{"gpu"}}
	dri := runningWith()
	dri.HostConfig.Devices = []container.DeviceMapping{{PathOnHost: "/dev/dri"}}
	mixed := cardHost(allListed...)
	mixed.Cards = append(mixed.Cards, gpu.Card{Vendor: "intel"})
	mixed.RenderNodes = hostWith(104).RenderNodes
	ready := cardHost(allListed...)
	mixedAll := mixed
	mixedAll.NVIDIADevices = allListed[:1]

	for name, tc := range map[string]struct {
		card string
		host gpu.Host
		c    *dockertypes.ContainerJSON
		want string
		asks bool
	}{
		"cdi by uuid":                  {"GPU-bbbb", ready, runningWith(cdiRequest("nvidia.com/gpu=GPU-bbbb")), "active", false},
		"cdi by index":                 {"GPU-bbbb", ready, runningWith(cdiRequest("nvidia.com/gpu=1")), "active", false},
		"gpu request by uuid":          {"GPU-bbbb", cardHost(), runningWith(container.DeviceRequest{DeviceIDs: []string{"GPU-bbbb"}, Capabilities: gpuCaps}), "active", false},
		"gpu request by index":         {"GPU-bbbb", cardHost(), runningWith(container.DeviceRequest{DeviceIDs: []string{"1"}, Capabilities: gpuCaps}), "active", false},
		"cdi with every card":          {"GPU-bbbb", ready, runningWith(cdiRequest("nvidia.com/gpu=all")), "pending", false},
		"request for every card":       {"GPU-bbbb", cardHost(), runningWith(container.DeviceRequest{Count: -1, Capabilities: gpuCaps}), "pending", false},
		"cdi of the other card":        {"GPU-bbbb", ready, runningWith(cdiRequest("nvidia.com/gpu=0")), "pending", false},
		"card not on the box":          {"GPU-zzzz", ready, nil, "unavailable", false},
		"card not on the box, index 0": {"GPU-zzzz", ready, runningWith(cdiRequest("nvidia.com/gpu=0")), "unavailable", false},
		"mixed, card gone, /dev/dri":   {"GPU-zzzz", mixed, dri, "active", false},
		"mixed, card here, /dev/dri":   {"GPU-bbbb", mixed, dri, "pending", false},
		"the file asks NVIDIA itself":  {"GPU-bbbb", ready, runningWith(cdiRequest("nvidia.com/gpu=all")), "active", true},
		"not running, card choosable":  {"GPU-bbbb", ready, nil, "pending", false},
		"not running, only =all":       {"GPU-bbbb", cardHost(allListed[0]), nil, "unavailable", false},
		"asks itself, choice ignored":  {"GPU-bbbb", cardHost(allListed[0]), nil, "pending", true},
		"mixed, only =all, /dev/dri":   {"GPU-bbbb", mixedAll, dri, "active", false},
		"partial list, listed card":    {"GPU-aaaa", cardHost(allListed[:2]...), nil, "pending", false},
		"partial list, other card":     {"GPU-bbbb", cardHost(allListed[:2]...), nil, "unavailable", false},
	} {
		if got := gpuState(true, tc.asks, tc.card, tc.host, tc.c); got != tc.want {
			t.Errorf("%s: gpuState = %q, want %q", name, got, tc.want)
		}
	}
}

// The list of the apps that have a card counts one running with every card, whatever its file chose.
func TestGPUAppHasCardIgnoresTheChoice(t *testing.T) {
	old := GPUInspectServices
	t.Cleanup(func() { GPUInspectServices = old })
	GPUInspectServices = func(context.Context, *ComposeApp) (map[string][]dockertypes.ContainerJSON, error) {
		return map[string][]dockertypes.ContainerJSON{"web": {*runningWith(cdiRequest("nvidia.com/gpu=all"))}}, nil
	}
	app := &ComposeApp{Services: types.Services{"web": cardSvc("GPU-bbbb", nil)}}

	if got := GPUServiceStates(context.Background(), app, cardHost(allListed...)); got["web"] != "pending" {
		t.Errorf("states = %v, want pending", got)
	}
	if has, err := GPUAppHasCard(context.Background(), app, cardHost(allListed...)); err != nil || !has {
		t.Errorf("has = %v, err = %v", has, err)
	}
}

func TestNvidiaSMIProbeIsNotHeldByAChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake nvidia-smi is a shell script")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "nvidia-smi"), []byte("#!/bin/sh\nsleep 30 &\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := nvidiaProbes().SMI(ctx)
	if took := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || took > 5*time.Second {
		t.Fatalf("the probe took %s: %v", took, err)
	}
}
