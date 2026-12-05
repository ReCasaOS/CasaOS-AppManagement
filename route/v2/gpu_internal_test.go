package v2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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

func TestGetGPUListsAReservedCardAndSaysSo(t *testing.T) {
	host := gpu.Host{Reserved: []gpu.Card{{Vendor: "amd", Name: "AMD GPU", Address: "0000:01:00.0", Reserved: true}}}
	gpuApps(t, nil, host, func() (map[string][]dockertypes.ContainerJSON, error) { return nil, nil })

	var body struct {
		Data struct {
			Cards  []struct{ Reserved bool } `json:"cards"`
			Usable bool                      `json:"usable"`
			Reason string                    `json:"reason"`
		} `json:"data"`
	}
	assert.NilError(t, json.Unmarshal(getGPU(t, true, codegen.GetGPUParams{}).Body.Bytes(), &body))
	assert.Assert(t, len(body.Data.Cards) == 1 && body.Data.Cards[0].Reserved && !body.Data.Usable && body.Data.Reason == "reserved_for_vms", "%+v", body.Data)
}

func TestGetGPUListsFreeAndReservedCards(t *testing.T) {
	host := usableHost()
	host.Reserved = []gpu.Card{{Vendor: "nvidia", Name: "RTX", Address: "0000:01:00.0", Reserved: true}}
	gpuApps(t, nil, host, func() (map[string][]dockertypes.ContainerJSON, error) { return nil, nil })

	var body struct {
		Data struct {
			Cards []map[string]interface{} `json:"cards"`
		} `json:"data"`
	}
	assert.NilError(t, json.Unmarshal(getGPU(t, true, codegen.GetGPUParams{}).Body.Bytes(), &body))
	assert.Equal(t, len(body.Data.Cards), 2, "%v", body.Data.Cards)
	for _, c := range body.Data.Cards {
		_, reserved := c["reserved"]
		assert.Equal(t, reserved, c["vendor"] == "nvidia", "only the reserved card says so: %v", c)
		_, reason := c["reason"]
		assert.Assert(t, !reason, "a card has no reason: %v", c)
	}
}

func TestGetGPUSaysWhichServicesUseACard(t *testing.T) {
	app := "plex"
	running := dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
		State: &dockertypes.ContainerState{Running: true},
		HostConfig: &dockercontainer.HostConfig{
			Resources: dockercontainer.Resources{DeviceRequests: []dockercontainer.DeviceRequest{{Driver: "nvidia"}}},
		},
	}}
	gpuApps(t, twoServices(), usableHost(), func() (map[string][]dockertypes.ContainerJSON, error) {
		return map[string][]dockertypes.ContainerJSON{"db": {running}}, nil
	})
	answer := getGPU(t, true, codegen.GetGPUParams{App: &app})
	assert.Assert(t, strings.Contains(answer.Body.String(), `"db":{"state":"off","uses_card":true}`), answer.Body.String())
	assert.Assert(t, strings.Contains(answer.Body.String(), `"web":{"state":"pending","uses_card":false}`), answer.Body.String())
}

func TestGetGPUOmitsReservedWhenNoCardIsReserved(t *testing.T) {
	gpuApps(t, nil, usableHost(), func() (map[string][]dockertypes.ContainerJSON, error) { return nil, nil })
	assert.Assert(t, !strings.Contains(getGPU(t, true, codegen.GetGPUParams{}).Body.String(), "reserved"))
}
