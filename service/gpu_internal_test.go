package service

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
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
	dri := types.DeviceMapping{Source: "/dev/dri", Target: "/dev/dri"}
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
			wantDevices: []types.DeviceMapping{dri}, wantGroups: []string{"104"}},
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
			if len(got.GroupAdd) != len(tc.wantGroups) || (len(tc.wantGroups) > 0 && !reflect.DeepEqual(got.GroupAdd, tc.wantGroups)) {
				t.Errorf("group_add = %v, want %v", got.GroupAdd, tc.wantGroups)
			}
		})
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
	svc := gpuSvc(true, func(s *types.ServiceConfig) { s.Devices = devs; s.GroupAdd = groups })
	a := &ComposeApp{Services: types.Services{"app": svc}}

	got := a.withGPU(hostWith(104))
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

func TestThroughCreateUnconfirmedStartIsNotAFailure(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, oneRenderNode)

	compose := &fakeCompose{startBlocks: true}
	handled, err := appOnDisk(t, true).throughCreate(context.Background(), compose, false)
	if !handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
}
