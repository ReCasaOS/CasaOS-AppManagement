package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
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
			wantDevices: []types.DeviceMapping{{Source: "/dev/dri/renderD128", Target: "/dev/dri/renderD128"}, dri},
			wantGroups:  []string{"104"}},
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
		SMI: func(context.Context) error { <-release; return errors.New(smi) },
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
				SMI: func(context.Context) error {
					if tc.hangSMI {
						<-release
					}
					return nil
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
		SMI:      func(context.Context) error { return smi },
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
				p.SMI = func(context.Context) error { <-release; return nil }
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
			p.SMI = func(ctx context.Context) error { probes++; return smi(ctx) }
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
		if got := gpuState(tc.wanted, tc.asks, tc.host, tc.c); got != tc.want {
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
	if want := map[string]ServiceGPU{"gpu": {"active", true}, "later": {"pending", false}, "plain": {"off", false}}; !reflect.DeepEqual(got, want) {
		t.Errorf("states = %v, want %v", got, want)
	}
}

// A service without our switch that runs with a card through its own keys is off, and uses a card.
func TestGPUServiceStatesSeesACardTheAppAskedForItself(t *testing.T) {
	old := GPUInspectServices
	t.Cleanup(func() { GPUInspectServices = old })
	GPUInspectServices = func(context.Context, *ComposeApp) (map[string][]dockertypes.ContainerJSON, error) {
		return map[string][]dockertypes.ContainerJSON{"own": {containerWith(true, false, container.DeviceRequest{Driver: "nvidia"})}, "idle": {containerWith(true, false)}}, nil
	}
	app := &ComposeApp{Services: types.Services{"own": gpuSvc(false, nil), "idle": gpuSvc(false, nil)}}
	got := GPUServiceStates(context.Background(), app, hostWith(1))
	if want := map[string]ServiceGPU{"own": {"off", true}, "idle": {"off", false}}; !reflect.DeepEqual(got, want) {
		t.Errorf("states = %v, want %v", got, want)
	}
}

// containerWith is an inspected container with the given state, the /dev/dri folder when dri, and requests.
func containerWith(running, paused bool, requests ...container.DeviceRequest) dockertypes.ContainerJSON {
	return dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
		State:      &dockertypes.ContainerState{Running: running, Paused: paused},
		HostConfig: &container.HostConfig{Resources: container.Resources{DeviceRequests: requests}},
	}}
}

func TestUsesCard(t *testing.T) {
	withDevice := func(running, paused bool, path string) dockertypes.ContainerJSON {
		c := containerWith(running, paused)
		c.HostConfig.Devices = []container.DeviceMapping{{PathOnHost: path}}
		return c
	}
	for name, tc := range map[string]struct {
		c    dockertypes.ContainerJSON
		want bool
	}{
		"/dev/dri folder":        {withDevice(true, false, "/dev/dri"), true},
		"single render node":     {withDevice(true, false, "/dev/dri/renderD128"), true},
		"by-path link":           {withDevice(true, false, "/dev/dri/by-path/pci-0000:00:02.0-render"), true},
		"nvidia device node":     {withDevice(true, false, "/dev/nvidia0"), true},
		"another device":         {withDevice(true, false, "/dev/ttyUSB0"), false},
		"nvidia device request":  {containerWith(true, false, container.DeviceRequest{Driver: "nvidia"}), true},
		"gpu capability":         {containerWith(true, false, container.DeviceRequest{Capabilities: [][]string{{"utility", "gpu"}}}), true},
		"CDI id":                 {containerWith(true, false, container.DeviceRequest{Driver: "cdi", DeviceIDs: []string{"nvidia.com/gpu=all"}}), true},
		"CDI id of another make": {containerWith(true, false, container.DeviceRequest{Driver: "cdi", DeviceIDs: []string{"amd.com/gpu=0"}}), false},
		"paused":                 {withDevice(false, true, "/dev/dri"), true},
		"exited":                 {withDevice(false, false, "/dev/dri"), false},
		"none":                   {containerWith(true, false), false},
	} {
		if got := usesCard(&tc.c); got != tc.want {
			t.Errorf("%s: usesCard = %v, want %v", name, got, tc.want)
		}
	}
	if usesCard(nil) || usesCard(&dockertypes.ContainerJSON{}) {
		t.Error("no container data must give false")
	}
}

// the host the VM module leaves when it keeps an NVIDIA card: a free Intel card beside it
func intelBesideReservedNvidia() gpu.Host {
	h := hostWith(104)
	h.Cards = []gpu.Card{{Vendor: "intel", Address: "0000:00:02.0", RenderNode: "/dev/dri/renderD128"}}
	h.Reserved = []gpu.Card{{Vendor: "nvidia", Address: "0000:01:00.0", Reserved: true, RenderNode: "/dev/dri/renderD129"}}
	return h
}

func stubByPath(t *testing.T, exists bool) {
	old := byPathExists
	byPathExists = func(string) bool { return exists }
	t.Cleanup(func() { byPathExists = old })
}

func TestWithGPUMapsEachFreeCardOnItsOwnWhenACardIsReserved(t *testing.T) {
	stubByPath(t, true)
	got := withGPU(gpuSvc(true, nil), intelBesideReservedNvidia())
	want := []types.DeviceMapping{{Source: "/dev/dri/by-path/pci-0000:00:02.0-render", Target: "/dev/dri/renderD128", Permissions: "rwm"}}
	if !reflect.DeepEqual(got.Devices, want) || !reflect.DeepEqual(got.GroupAdd, []string{"104"}) {
		t.Fatalf("want %+v and group 104, got %+v %v", want, got.Devices, got.GroupAdd)
	}
}

func TestWithGPUKeepsTheFolderWithoutTheByPathLink(t *testing.T) {
	stubByPath(t, false)
	got := withGPU(gpuSvc(true, nil), intelBesideReservedNvidia())
	want := []types.DeviceMapping{{Source: gpu.DevDRI, Target: gpu.DevDRI, Permissions: "rwm"}}
	if !reflect.DeepEqual(got.Devices, want) {
		t.Fatalf("want the folder, got %+v", got.Devices)
	}
}

func TestWithGPUKeepsTheFolderWhenNothingIsReserved(t *testing.T) {
	stubByPath(t, true) // the link exists, and is not looked at
	h := intelBesideReservedNvidia()
	h.Reserved = nil
	got := withGPU(gpuSvc(true, nil), h)
	want := []types.DeviceMapping{{Source: gpu.DevDRI, Target: gpu.DevDRI, Permissions: "rwm"}}
	if !reflect.DeepEqual(got.Devices, want) {
		t.Fatalf("want the folder, got %+v", got.Devices)
	}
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
	if got, want := GPUServiceStates(context.Background(), app, host), map[string]ServiceGPU{"own": {"active", false}, "ours": {"pending", false}}; !reflect.DeepEqual(got, want) {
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

	if got, want := GPUServiceStates(context.Background(), app, hostWith(1)), map[string]ServiceGPU{"gpu": {"pending", false}, "plain": {"off", false}}; !reflect.DeepEqual(got, want) {
		t.Errorf("usable host: %v, want %v", got, want)
	}
	if got := GPUServiceStates(context.Background(), app, gpu.Host{}); got["gpu"].State != "unavailable" {
		t.Errorf("unusable host: %v", got)
	}
}

// onlyCardReserved is the host the VM module leaves: its single card is kept for a virtual machine.
func onlyCardReserved() gpu.Host {
	return gpu.Host{Reserved: []gpu.Card{{Vendor: "amd", Address: "0000:01:00.0", Reserved: true}}}
}

// The only card is in the reservation file: Detect, on a fake tree, leaves nothing for the app.
func TestAppWantingAReservedCardStartsWithoutIt(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	pci, dri := t.TempDir(), t.TempDir()
	card := filepath.Join(pci, "0000:01:00.0")
	for f, v := range map[string]string{"class": "0x030000", "vendor": "0x1002", "device": "0x73bf"} {
		if err := os.MkdirAll(filepath.Join(card, "drm", "renderD128"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(card, f), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dri, "renderD128"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	reserved := filepath.Join(t.TempDir(), "gpu-reserved")
	if err := os.WriteFile(reserved, []byte("0000:01:00.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stubDetectGPU(t, func() gpu.Host {
		return gpu.Detect(pci, dri, reserved, func(string) (int, error) { return 104, nil })
	})

	compose := &fakeCompose{}
	handled, err := appOnDisk(t, true).throughCreate(context.Background(), compose, false)
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	got := compose.created.Services["web"]
	if len(got.Devices) != 0 || len(got.GroupAdd) != 0 || len(got.Gpus) != 0 {
		t.Fatalf("no device, group or NVIDIA request for a reserved card, got %+v %v %v", got.Devices, got.GroupAdd, got.Gpus)
	}
}

func reservedNvidia() gpu.Card {
	return gpu.Card{Vendor: "nvidia", Address: "0000:01:00.0", Reserved: true}
}

// hostAfterProbe is what detectGPU makes of h when the probe would answer ready.
func hostAfterProbe(h gpu.Host) gpu.Host {
	return withNvidiaProbe(h, func(gpu.Host) (string, bool) { return gpu.NvidiaReady, true })
}

func TestReservedNvidiaBesideFreeIntelGetsDRIAndNoNvidiaRequest(t *testing.T) {
	h := hostWith(104)
	h.Cards = []gpu.Card{{Vendor: "intel"}}
	h.Reserved = []gpu.Card{reservedNvidia()}
	got := withGPU(gpuSvc(true, nil), hostAfterProbe(h))
	if len(got.Devices) != 1 || got.Devices[0].Source != gpu.DevDRI || !reflect.DeepEqual(got.GroupAdd, []string{"104"}) || len(got.Gpus) != 0 {
		t.Fatalf("want /dev/dri, group 104, nothing NVIDIA, got %+v %v %v", got.Devices, got.GroupAdd, got.Gpus)
	}
}

func TestOnlyNvidiaReservedGetsNothingEvenIfTheProbeSaysReady(t *testing.T) {
	h := gpu.Host{Reserved: []gpu.Card{reservedNvidia()}}
	got := withGPU(gpuSvc(true, nil), hostAfterProbe(h))
	if len(got.Devices) != 0 || len(got.GroupAdd) != 0 || len(got.Gpus) != 0 {
		t.Fatalf("nothing GPU expected, got %+v %v %v", got.Devices, got.GroupAdd, got.Gpus)
	}
}
