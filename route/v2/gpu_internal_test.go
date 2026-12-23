package v2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	dockertypes "github.com/docker/docker/api/types"
	dockercontainer "github.com/docker/docker/api/types/container"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

func getGPU(t *testing.T, owner bool, params codegen.GetGPUParams) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	if owner {
		request = internalRequest(t, request)
	} else {
		request.RemoteAddr = "203.0.113.5:40000"
		request.Header.Set("user_id", "2")
	}
	recorder := httptest.NewRecorder()
	assert.NilError(t, (&AppManagement{}).GetGPU(echo.New().NewContext(request, recorder), params))

	return recorder
}

func TestGetGPUForbiddenForUser(t *testing.T) {
	assert.Equal(t, getGPU(t, false, codegen.GetGPUParams{}).Code, http.StatusForbidden)
}

func TestGetGPUHostOnly(t *testing.T) {
	gpuApps(t, nil, usableHost(), nil)
	answer := getGPU(t, true, codegen.GetGPUParams{})
	assert.Equal(t, answer.Code, http.StatusOK)

	var body map[string]map[string]json.RawMessage
	assert.NilError(t, json.Unmarshal(answer.Body.Bytes(), &body))
	assert.Assert(t, body["data"]["cards"] != nil && body["data"]["usable"] != nil, answer.Body.String())
	_, has := body["data"]["services"]
	assert.Assert(t, !has, "no services without ?app=: %s", answer.Body.String())
}

// gpuApps stubs the app list, the host and the inspect: no Docker.
func gpuApps(t *testing.T, apps map[string]*service.ComposeApp, host gpu.Host, inspect func() (map[string][]dockertypes.ContainerJSON, error)) {
	t.Helper()
	oldList, oldHost, oldInspect := listComposeApps, service.GPUHost, service.GPUInspectServices
	t.Cleanup(func() { listComposeApps, service.GPUHost, service.GPUInspectServices = oldList, oldHost, oldInspect })
	gpuGiven.apps = nil // each stub is asked, not the list kept from the test before
	listComposeApps = func(echo.Context) (map[string]*service.ComposeApp, error) { return apps, nil }
	service.GPUHost = func() gpu.Host { return host }
	service.GPUInspectServices = func(context.Context, *service.ComposeApp) (map[string][]dockertypes.ContainerJSON, error) {
		return inspect()
	}
}

func gpuService(name string, wants bool) types.ServiceConfig {
	s := types.ServiceConfig{Name: name, Extensions: types.Extensions{}}
	if wants {
		s.Extensions["x-casaos"] = map[string]interface{}{"gpu": true}
	}
	return s
}

func usableHost() gpu.Host {
	return gpu.Host{Cards: []gpu.Card{{Vendor: "intel", Name: "Intel GPU"}}, RenderNodes: []gpu.RenderNode{{Path: "/dev/dri/renderD128"}}}
}

func twoServices() map[string]*service.ComposeApp {
	return map[string]*service.ComposeApp{
		"plex": {Name: "plex", Services: types.Services{"web": gpuService("web", true), "db": gpuService("db", false)}},
		"nil":  nil,
	}
}

func servicesOf(t *testing.T, answer *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	assert.Equal(t, answer.Code, http.StatusOK, answer.Body.String())
	var body struct {
		Data struct {
			Usable   bool `json:"usable"`
			Services map[string]struct {
				State string `json:"state"`
			} `json:"services"`
		} `json:"data"`
	}
	assert.NilError(t, json.Unmarshal(answer.Body.Bytes(), &body))
	out := map[string]string{}
	for name, s := range body.Data.Services {
		out[name] = s.State
	}
	return out
}

func TestGetGPUUnknownOrNilAppIs404(t *testing.T) {
	gpuApps(t, twoServices(), usableHost(), func() (map[string][]dockertypes.ContainerJSON, error) { return nil, nil })
	for _, app := range []string{"nope", "nil"} {
		app := app
		assert.Equal(t, getGPU(t, true, codegen.GetGPUParams{App: &app}).Code, http.StatusNotFound, app)
	}
}

func TestGetGPUListsEveryServiceOfTheApp(t *testing.T) {
	dri := dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
		State: &dockertypes.ContainerState{Running: true},
		HostConfig: &dockercontainer.HostConfig{
			Resources: dockercontainer.Resources{Devices: []dockercontainer.DeviceMapping{{PathOnHost: "/dev/dri"}}},
		},
	}}
	app := "plex"

	gpuApps(t, twoServices(), usableHost(), func() (map[string][]dockertypes.ContainerJSON, error) {
		return map[string][]dockertypes.ContainerJSON{"web": {dri}}, nil
	})
	assert.DeepEqual(t, servicesOf(t, getGPU(t, true, codegen.GetGPUParams{App: &app})), map[string]string{"web": "active", "db": "off"})

	gpuApps(t, twoServices(), usableHost(), func() (map[string][]dockertypes.ContainerJSON, error) { return nil, nil })
	assert.DeepEqual(t, servicesOf(t, getGPU(t, true, codegen.GetGPUParams{App: &app})), map[string]string{"web": "pending", "db": "off"})
}

func TestGetGPUSurvivesADockerError(t *testing.T) {
	logger.LogInitConsoleOnly()
	app := "plex"
	gpuApps(t, twoServices(), usableHost(), func() (map[string][]dockertypes.ContainerJSON, error) { return nil, errors.New("docker is down") })
	answer := getGPU(t, true, codegen.GetGPUParams{App: &app})
	assert.DeepEqual(t, servicesOf(t, answer), map[string]string{"web": "pending", "db": "off"})
	assert.Assert(t, strings.Contains(answer.Body.String(), `"usable":true`), answer.Body.String())

	gpuApps(t, twoServices(), gpu.Host{}, func() (map[string][]dockertypes.ContainerJSON, error) { return nil, errors.New("docker is down") })
	assert.DeepEqual(t, servicesOf(t, getGPU(t, true, codegen.GetGPUParams{App: &app})), map[string]string{"web": "unavailable", "db": "off"})
}

// gpuData answers the route for host and returns the raw data object.
func gpuData(t *testing.T, host gpu.Host) map[string]json.RawMessage {
	t.Helper()
	gpuApps(t, nil, host, nil)
	answer := getGPU(t, true, codegen.GetGPUParams{})
	assert.Equal(t, answer.Code, http.StatusOK, answer.Body.String())
	var body struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	assert.NilError(t, json.Unmarshal(answer.Body.Bytes(), &body))
	return body.Data
}

func TestGetGPUSaysWhatTheNvidiaCardLacks(t *testing.T) {
	intel, nvidia := usableHost(), gpu.Card{Vendor: "nvidia", Name: "RTX"}

	both := intel
	both.Cards = append(both.Cards, nvidia)
	both.NVIDIA = gpu.NvidiaNoToolkit
	data := gpuData(t, both)
	assert.Equal(t, string(data["usable"]), "true")
	_, hasReason := data["reason"]
	assert.Assert(t, !hasReason, "reason must stay absent while Intel serves: %v", data)
	assert.Equal(t, string(data["nvidia"]), `{"state":"no_toolkit"}`)

	_, hasNvidia := gpuData(t, intel)["nvidia"]
	assert.Assert(t, !hasNvidia, "no NVIDIA probed, no nvidia key")

	only := gpu.Host{Cards: []gpu.Card{nvidia}, NVIDIA: gpu.NvidiaNoDriver}
	data = gpuData(t, only)
	assert.Equal(t, string(data["usable"]), "false")
	assert.Equal(t, string(data["reason"]), `"nvidia_no_driver"`)
	assert.Equal(t, string(data["nvidia"]), `{"state":"no_driver"}`)

	only.NVIDIA = gpu.NvidiaReady
	data = gpuData(t, only)
	assert.Equal(t, string(data["usable"]), "true")
	assert.Equal(t, string(data["nvidia"]), `{"state":"ready"}`)

	// no PCI card (a passthrough the PCI scan misses), nvidia-smi on the PATH, no toolkit, no render node
	data = gpuData(t, gpu.Host{NVIDIA: gpu.NvidiaNoToolkit})
	assert.Equal(t, string(data["usable"]), "false")
	assert.Equal(t, string(data["reason"]), `"nvidia_no_toolkit"`)
	assert.Equal(t, string(data["nvidia"]), `{"state":"no_toolkit"}`)
}

// withCard is a running container that was given the card.
func withCard() dockertypes.ContainerJSON {
	return dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
		State: &dockertypes.ContainerState{Running: true},
		HostConfig: &dockercontainer.HostConfig{Resources: dockercontainer.Resources{
			DeviceRequests: []dockercontainer.DeviceRequest{{Capabilities: [][]string{{"gpu"}}}},
		}},
	}}
}

func wantingApp(name string) *service.ComposeApp {
	return &service.ComposeApp{Name: name, Services: types.Services{"web": gpuService("web", true)}}
}

// titled gives the app the title its store block would.
func titled(a *service.ComposeApp, title string) *service.ComposeApp {
	a.Extensions = types.Extensions{"x-casaos": map[string]interface{}{"title": map[string]interface{}{"en_us": title}}}
	return a
}

// appsOf answers the route without `app` and gives the ids of `apps`, nil when the key is absent.
func appsOf(t *testing.T, params codegen.GetGPUParams) []string {
	t.Helper()
	answer := getGPU(t, true, params)
	assert.Equal(t, answer.Code, http.StatusOK, answer.Body.String())
	var body struct {
		Data struct {
			Cards []json.RawMessage `json:"cards"`
			Apps  *[]struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			} `json:"apps"`
		} `json:"data"`
	}
	assert.NilError(t, json.Unmarshal(answer.Body.Bytes(), &body))
	assert.Assert(t, body.Data.Cards != nil, answer.Body.String())
	if body.Data.Apps == nil {
		return nil
	}
	ids := []string{}
	for _, app := range *body.Data.Apps {
		assert.Assert(t, app.Title != "", answer.Body.String())
		ids = append(ids, app.ID)
	}
	return ids
}

func TestGetGPUListsTheAppsThatHaveTheCard(t *testing.T) {
	logger.LogInitConsoleOnly()
	// the titles sort the other way round from the ids, and "mid" has none: its id stands in
	apps := map[string]*service.ComposeApp{
		"zeta": titled(wantingApp("zeta"), "Apple"), "alpha": titled(wantingApp("alpha"), "zebra"), "mid": wantingApp("mid"),
		"idle":  wantingApp("idle"),
		"plain": {Name: "plain", Services: types.Services{"web": gpuService("web", false)}},
	}
	asked := 0
	gpuApps(t, apps, usableHost(), nil)
	service.GPUInspectServices = func(_ context.Context, a *service.ComposeApp) (map[string][]dockertypes.ContainerJSON, error) {
		asked++
		if a.Name == "idle" { // given the card in its file, no container: pending, not listed
			return nil, nil
		}
		return map[string][]dockertypes.ContainerJSON{"web": {withCard()}}, nil
	}

	assert.DeepEqual(t, appsOf(t, codegen.GetGPUParams{}), []string{"zeta", "mid", "alpha"})
	assert.Equal(t, asked, 4, "Docker is asked for the apps that ask for the card, not for the others")

	// a second dashboard within the half minute gets the list that was kept
	assert.DeepEqual(t, appsOf(t, codegen.GetGPUParams{}), []string{"zeta", "mid", "alpha"})
	assert.Equal(t, asked, 4)
	gpuGiven.at = time.Now().Add(-gpuGivenKept)
	appsOf(t, codegen.GetGPUParams{})
	assert.Equal(t, asked, 8)
}

func TestGetGPUAppsIsEmptyNotAbsent(t *testing.T) {
	gpuApps(t, map[string]*service.ComposeApp{"plain": {Name: "plain", Services: types.Services{"web": gpuService("web", false)}}}, usableHost(), nil)
	assert.DeepEqual(t, appsOf(t, codegen.GetGPUParams{}), []string{})
	assert.Assert(t, strings.Contains(getGPU(t, true, codegen.GetGPUParams{}).Body.String(), `"apps":[]`))
}

// A Docker failure is not "no app has it": the list is left out, and not kept for the next ask.
func TestGetGPUAppsSkipsANilAppAndIsAbsentOnADockerError(t *testing.T) {
	logger.LogInitConsoleOnly()
	gpuApps(t, twoServices(), usableHost(), func() (map[string][]dockertypes.ContainerJSON, error) { return nil, errors.New("docker is down") })
	assert.Assert(t, appsOf(t, codegen.GetGPUParams{}) == nil)

	service.GPUInspectServices = func(context.Context, *service.ComposeApp) (map[string][]dockertypes.ContainerJSON, error) {
		return map[string][]dockertypes.ContainerJSON{"web": {withCard()}}, nil
	}
	assert.DeepEqual(t, appsOf(t, codegen.GetGPUParams{}), []string{"plex"})
}

func TestGetGPUWithAppHasNoAppsField(t *testing.T) {
	app := "plex"
	gpuApps(t, twoServices(), usableHost(), func() (map[string][]dockertypes.ContainerJSON, error) {
		return map[string][]dockertypes.ContainerJSON{"web": {withCard()}}, nil
	})
	assert.Assert(t, appsOf(t, codegen.GetGPUParams{App: &app}) == nil)
}

func TestGetGPUAppsAbsentWhenTheListFails(t *testing.T) {
	logger.LogInitConsoleOnly()
	gpuApps(t, nil, usableHost(), nil)
	listComposeApps = func(echo.Context) (map[string]*service.ComposeApp, error) { return nil, errors.New("no apps") }
	assert.Assert(t, appsOf(t, codegen.GetGPUParams{}) == nil)
}

func TestGetGPUListsTheNvidiaCards(t *testing.T) {
	all, zero := "nvidia.com/gpu=all", "nvidia.com/gpu=0"
	for name, tc := range map[string]struct {
		state     string
		devices   []string
		alone     [2]bool
		choosable bool
	}{
		"uuid names listed": {gpu.NvidiaReady, []string{all, "nvidia.com/gpu=GPU-aaaa", "nvidia.com/gpu=GPU-bbbb"}, [2]bool{true, true}, true},
		"all only":          {gpu.NvidiaReady, []string{all}, [2]bool{false, false}, false},
		"one card named":    {gpu.NvidiaReady, []string{all, zero}, [2]bool{true, false}, false},
		"not ready":         {gpu.NvidiaNoToolkit, nil, [2]bool{false, false}, false},
	} {
		host := gpu.Host{
			NVIDIA:        tc.state,
			NVIDIACards:   []gpu.NvidiaCard{{Index: 0, UUID: "GPU-aaaa", Name: "RTX 3060"}, {Index: 1, UUID: "GPU-bbbb", Name: "RTX 4090"}},
			NVIDIADevices: tc.devices,
		}
		var got struct {
			Cards     []map[string]any `json:"cards"`
			Choosable *bool            `json:"choosable"`
		}
		assert.NilError(t, json.Unmarshal(gpuData(t, host)["nvidia"], &got))
		// maps, so that the keys are pinned to their exact case
		assert.DeepEqual(t, got.Cards, []map[string]any{
			{"index": float64(0), "uuid": "GPU-aaaa", "name": "RTX 3060", "alone": tc.alone[0]},
			{"index": float64(1), "uuid": "GPU-bbbb", "name": "RTX 4090", "alone": tc.alone[1]},
		})
		assert.Assert(t, got.Choosable != nil && *got.Choosable == tc.choosable, name)
	}

	assert.Equal(t, string(gpuData(t, gpu.Host{NVIDIA: gpu.NvidiaReady})["nvidia"]), `{"state":"ready"}`)
}
