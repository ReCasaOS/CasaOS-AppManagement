package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
)

// fakeCompose stands in for the two halves of compose's Up. Start records that it was
// reached at all, which is the property under test.
type fakeCompose struct {
	createErr    error
	startErr     error
	startCalled  bool
	startOptions api.StartOptions
	startErrs    []error // when set, the error of each Start in turn (nil past the end), instead of startErr
	createErrs   []error // the error of each Create in turn, createErr past the end
	created      *types.Project
	creates      []*types.Project    // every project Create was given
	createOpts   []api.CreateOptions // the options of every Create
	starts       []*types.Project    // every project Start was given
	calls        []string
	startBlocks  bool // Start waits for ctx, as a wait that never confirms
}

func (f *fakeCompose) Create(_ context.Context, project *types.Project, options api.CreateOptions) error {
	f.created = project
	f.createOpts = append(f.createOpts, options)
	f.creates = append(f.creates, project)
	f.calls = append(f.calls, "create")
	if n := len(f.creates); n <= len(f.createErrs) {
		return f.createErrs[n-1]
	}
	return f.createErr
}

func (f *fakeCompose) Stop(context.Context, string, api.StopOptions) error {
	f.calls = append(f.calls, "stop")
	return nil
}

func (f *fakeCompose) Start(ctx context.Context, _ string, options api.StartOptions) error {
	f.startCalled = true
	f.calls = append(f.calls, "start")
	if f.startBlocks {
		<-ctx.Done()
		return ctx.Err()
	}
	f.startOptions = options
	f.starts = append(f.starts, options.Project)
	if f.startErrs != nil {
		if n := len(f.starts); n <= len(f.startErrs) {
			return f.startErrs[n-1]
		}
		return nil
	}
	return f.startErr
}

// Everything compose does before convergence -- resolving an image that does not exist,
// creating a network or a volume, rejecting a duplicate container_name -- fails with the
// PREVIOUS definition's containers still running and healthy. If such a failure reached
// the settled check, those containers would answer for a definition they were never
// created from: the apply would be recorded as "started but unconfirmed", the new
// compose file kept, and the backup dropped over an app that cannot start from it.
//
// So the create must not go through waitForApp at all, and its error must be an ordinary
// failed apply.
func TestUpDoesNotJudgeAFailureThatNeverReachedTheContainers(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)

	app := &ComposeApp{Name: "nextcloud"}
	missing := errors.New("manifest for nextcloud:38 not found")
	compose := &fakeCompose{createErr: missing}

	err := app.up(context.Background(), compose, false)
	if !errors.Is(err, missing) {
		t.Fatalf("compose's own error must reach the caller, got %v", err)
	}
	if errors.Is(err, errUpNotConfirmed) || keepNewDefinition(err) {
		t.Fatal("a create that failed is a failed apply: the new compose file must be rolled back")
	}
	if compose.startCalled {
		t.Fatal("nothing may be started once the create failed")
	}
}

// And the other half still holds: once the containers exist they are the new definition,
// so a start that will not confirm is judged by them.
func TestUpStartsWhatItCreated(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)

	app := &ComposeApp{Name: "nextcloud"}
	compose := &fakeCompose{}

	if err := app.up(context.Background(), compose, false); err != nil {
		t.Fatalf("an app that came up must not be an error: %v", err)
	}
	if !compose.startCalled {
		t.Fatal("a created app must then be started")
	}
}

// compose rebuilds a project it is not given from the containers' labels, and labels carry no
// post_start or pre_start hook: a container CasaOS created never ran them. The start is given
// the app's own project, which is where the hooks are.
func TestUpStartsWithTheProjectItsHooksComeFrom(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)

	app := &ComposeApp{Name: "jarvis", Services: types.Services{
		"web": {Name: "web", PostStart: []types.ServiceHook{{Command: types.ShellCommand{"touch", "/tmp/started"}}}},
	}}
	compose := &fakeCompose{}

	if err := app.up(context.Background(), compose, false); err != nil {
		t.Fatalf("an app that came up must not be an error: %v", err)
	}
	project := compose.startOptions.Project
	if project == nil || len(project.Services["web"].PostStart) != 1 {
		t.Fatal("the start must be given the app's project, which is where its hooks are")
	}
}

func gpuApp() *ComposeApp {
	return &ComposeApp{Name: "jellyfin", Services: types.Services{
		"web": {Name: "web", Extensions: map[string]any{
			common.ComposeExtensionNameXCasaOS: map[string]interface{}{common.ComposeExtensionPropertyNameGPU: true},
		}},
	}}
}

func stubDetectGPU(t *testing.T, f func() gpu.Host) {
	old := detectGPU
	detectGPU = f
	t.Cleanup(func() { detectGPU = old })
}

func oneRenderNode() gpu.Host {
	return gpu.Host{RenderNodes: []gpu.RenderNode{{Path: "/dev/dri/renderD128", GID: 104}}}
}

func requireGPUDerived(t *testing.T, project *types.Project, app *ComposeApp) {
	t.Helper()
	got := project.Services["web"]
	if len(got.Devices) != 1 || !reflect.DeepEqual(got.Devices[0], types.DeviceMapping{Source: gpu.DevDRI, Target: gpu.DevDRI, Permissions: "rwm"}) || len(got.GroupAdd) != 1 || got.GroupAdd[0] != "104" {
		t.Fatalf("compose must get /dev/dri and group 104, got %+v %v", got.Devices, got.GroupAdd)
	}
	if w := app.Services["web"]; len(w.Devices) != 0 || len(w.GroupAdd) != 0 {
		t.Fatal("the app itself must not carry the derived keys")
	}
}

func TestUpGivesGPU(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, oneRenderNode)

	app, compose := gpuApp(), &fakeCompose{}
	if err := app.up(context.Background(), compose, false); err != nil {
		t.Fatal(err)
	}
	requireGPUDerived(t, compose.created, app)
	requireGPUDerived(t, compose.startOptions.Project, app)
}

func TestUpWithoutGPUIntentUnchanged(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, func() gpu.Host { t.Fatal("detectGPU must not run for an app without the intent"); return gpu.Host{} })

	app, compose := &ComposeApp{Name: "nextcloud"}, &fakeCompose{}
	if err := app.up(context.Background(), compose, false); err != nil {
		t.Fatal(err)
	}
	if compose.created != (*types.Project)(app) {
		t.Fatal("the project handed to compose must be the app itself")
	}
}

func TestUpGPUWantedNoneUsable(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, func() gpu.Host { return gpu.Host{} })

	app, compose := gpuApp(), &fakeCompose{}
	if err := app.up(context.Background(), compose, false); err != nil {
		t.Fatal(err)
	}
	if compose.created == nil || len(compose.created.Services["web"].Devices) != 0 {
		t.Fatal("Create must run, without /dev/dri")
	}
}

// a render node and an NVIDIA stack said ready
func readyWithNode() gpu.Host {
	h := oneRenderNode()
	h.NVIDIA = gpu.NvidiaReady
	return h
}

func requireNvidiaRequest(t *testing.T, project *types.Project, want bool) {
	t.Helper()
	got := project.Services["web"].Gpus
	if want && !reflect.DeepEqual(got, []types.DeviceRequest{{Count: -1}}) {
		t.Fatalf("compose must get the NVIDIA request, got %+v", got)
	}
	if !want && len(got) != 0 {
		t.Fatalf("compose must get no NVIDIA request, got %+v", got)
	}
}

func TestUpGivesNvidia(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, readyWithNode)

	app, compose := gpuApp(), &fakeCompose{}
	if err := app.up(context.Background(), compose, false); err != nil {
		t.Fatal(err)
	}
	requireGPUDerived(t, compose.created, app)
	requireNvidiaRequest(t, compose.created, true)
	requireNvidiaRequest(t, compose.startOptions.Project, true)
	if len(app.Services["web"].Gpus) != 0 {
		t.Fatal("the app itself must not carry the derived request")
	}
}

// Docker 29 without NVIDIA creates the container with the request and refuses to start it
// ("failed to discover GPU vendor from CDI"): the app is created and started again without it.
func TestUpStartsAgainWithoutTheNvidiaRequestDockerCannotServe(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, readyWithNode)

	app := gpuApp()
	compose := &fakeCompose{startErrs: []error{errors.New("failed to discover GPU vendor from CDI: no known GPU vendor found")}}
	if err := app.up(context.Background(), compose, false); err != nil {
		t.Fatalf("the second attempt came up: %v", err)
	}
	if !reflect.DeepEqual(compose.calls, []string{"create", "start", "create", "start"}) {
		t.Fatalf("calls: %v", compose.calls)
	}
	requireNvidiaRequest(t, compose.creates[0], true)
	requireNvidiaRequest(t, compose.creates[1], false)
	requireGPUDerived(t, compose.creates[1], app) // /dev/dri stays
	requireNvidiaRequest(t, compose.starts[1], false)
}

func TestUpRetryWithoutNvidiaIsOnceAndOnlyForOurRequest(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)

	refused, again := errors.New("no known GPU vendor"), errors.New("still refused")
	fileAsks := gpuApp()
	web := fileAsks.Services["web"]
	web.Gpus = []types.DeviceRequest{{Driver: "nvidia", Count: 1}}
	fileAsks.Services["web"] = web

	for name, tc := range map[string]struct {
		app      *ComposeApp
		host     func() gpu.Host
		errs     []error
		want     error
		creates  int
		noDetect bool
	}{
		"start not confirmed":      {gpuApp(), readyWithNode, []error{fmt.Errorf("x: %w", errUpNotConfirmed)}, errUpNotConfirmed, 1, false},
		"request from the file":    {fileAsks, readyWithNode, []error{refused}, refused, 1, false},
		"app without the intent":   {&ComposeApp{Name: "plain", Services: types.Services{"web": {Name: "web"}}}, nil, []error{refused}, refused, 1, true},
		"no NVIDIA, DRI only":      {gpuApp(), oneRenderNode, []error{refused}, refused, 1, false},
		"second attempt fails too": {gpuApp(), readyWithNode, []error{refused, again}, again, 2, false},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.noDetect {
				stubDetectGPU(t, func() gpu.Host { t.Fatal("detectGPU must not run for an app without the intent"); return gpu.Host{} })
			} else {
				stubDetectGPU(t, tc.host)
			}
			compose := &fakeCompose{startErrs: tc.errs}
			if err := tc.app.up(context.Background(), compose, false); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if len(compose.creates) != tc.creates || len(compose.starts) != tc.creates {
				t.Fatalf("calls: %v, want %d create(s) and start(s)", compose.calls, tc.creates)
			}
		})
	}
}

// The CDI form of our request is dropped the same way, /dev/dri kept; a file's own CDI device is
// not ours: no retry.
func TestUpStartsAgainWithoutOurCDIDevice(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, func() gpu.Host { h := readyWithNode(); h.NVIDIACDI = true; return h })
	cdi := types.DeviceMapping{Source: gpu.NvidiaCDIAll, Target: gpu.NvidiaCDIAll, Permissions: "rwm"}

	app := gpuApp()
	refused := errors.New("unresolvable CDI devices nvidia.com/gpu=all")
	compose := &fakeCompose{startErrs: []error{refused}}
	if err := app.up(context.Background(), compose, false); err != nil {
		t.Fatalf("the second attempt came up: %v", err)
	}
	if !reflect.DeepEqual(compose.calls, []string{"create", "start", "create", "start"}) {
		t.Fatalf("calls: %v", compose.calls)
	}
	if first := compose.creates[0].Services["web"]; !slices.ContainsFunc(first.Devices, func(d types.DeviceMapping) bool { return reflect.DeepEqual(d, cdi) }) || len(first.Gpus) != 0 {
		t.Fatalf("first Create: devices %+v gpus %+v, want the CDI device and no gpus", first.Devices, first.Gpus)
	}
	requireGPUDerived(t, compose.creates[1], app) // /dev/dri alone stays
	requireNvidiaRequest(t, compose.creates[1], false)

	own := gpuApp()
	web := own.Services["web"]
	web.Devices = []types.DeviceMapping{{Source: "nvidia.com/gpu=0", Target: "nvidia.com/gpu=0", Permissions: "rwm"}}
	own.Services["web"] = web
	compose = &fakeCompose{startErrs: []error{refused}}
	if err := own.up(context.Background(), compose, false); !errors.Is(err, refused) || len(compose.creates) != 1 {
		t.Fatalf("the file's own CDI device: err %v, calls %v, want one attempt", err, compose.calls)
	}
}

// A Create that fails on a ready host (a missing image, a port clash) is not a card Docker refused.
func TestUpDoesNotRetryAFailedCreate(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, readyWithNode)

	missing := errors.New("manifest unknown")
	compose := &fakeCompose{createErr: missing}
	if err := gpuApp().up(context.Background(), compose, false); !errors.Is(err, missing) {
		t.Fatalf("err = %v", err)
	}
	if !reflect.DeepEqual(compose.calls, []string{"create"}) {
		t.Fatalf("calls: %v, want one Create only", compose.calls)
	}
}

// The retry drops only the request the derivation added, not one a service's file wrote.
func TestUpRetryKeepsTheFilesOwnRequest(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, readyWithNode)

	own := []types.DeviceRequest{{Driver: "nvidia", Count: 1}}
	app := gpuApp()
	app.Services["own"] = types.ServiceConfig{Name: "own", Gpus: own, Extensions: app.Services["web"].Extensions}
	compose := &fakeCompose{startErrs: []error{errors.New("no known GPU vendor")}}
	if err := app.up(context.Background(), compose, false); err != nil {
		t.Fatal(err)
	}
	if len(compose.creates) != 2 {
		t.Fatalf("calls: %v", compose.calls)
	}
	requireNvidiaRequest(t, compose.creates[0], true)
	requireNvidiaRequest(t, compose.creates[1], false)
	for i, c := range compose.creates {
		if !reflect.DeepEqual(c.Services["own"].Gpus, own) {
			t.Fatalf("create %d: the file's own request = %+v, want %+v", i, c.Services["own"].Gpus, own)
		}
	}
}

func TestCreateGivesGPU(t *testing.T) {
	logger.LogInitConsoleOnly()
	stubDetectGPU(t, oneRenderNode)

	app, compose := gpuApp(), &fakeCompose{}
	if err := app.Create(context.Background(), api.CreateOptions{}, compose); err != nil {
		t.Fatal(err)
	}
	requireGPUDerived(t, compose.created, app)
}

// A file's own NVIDIA CDI device is not a path: prepareSources (and PullAndInstall, through the
// same predicate) keeps it for a service that asks for the GPU, so the derivation sees it and adds
// neither nvidia.com/gpu=all nor a retry. A service that does not ask drops it, as before; a
// missing host path is dropped for both.
func TestPrepareSourcesKeepsTheNvidiaDeviceTheFileNames(t *testing.T) {
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	stubDetectGPU(t, func() gpu.Host { return gpu.Host{NVIDIA: gpu.NvidiaReady, NVIDIACDI: true} })
	card0 := types.DeviceMapping{Source: "nvidia.com/gpu=0", Target: "nvidia.com/gpu=0", Permissions: "rwm"}

	load := func(intent bool) *ComposeApp {
		y := "name: web\nservices:\n  web:\n    image: alpine\n    devices:\n      - nvidia.com/gpu=0\n      - /dev/casaos-no-such-device:/dev/x\n"
		if intent {
			y += "    x-casaos:\n      gpu: true\n"
		}
		f := filepath.Join(t.TempDir(), "docker-compose.yml")
		if err := os.WriteFile(f, []byte(y), 0o600); err != nil {
			t.Fatal(err)
		}
		app, err := LoadComposeAppFromConfigFile("web", f)
		if err != nil {
			t.Fatal(err)
		}
		if err := app.prepareSources(); err != nil {
			t.Fatal(err)
		}
		return app
	}

	app := load(true)
	refused := errors.New("unresolvable CDI devices nvidia.com/gpu=0")
	compose := &fakeCompose{startErrs: []error{refused}}
	if err := app.up(context.Background(), compose, false); !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the file's own request reported, not retried", err)
	}
	if len(compose.creates) != 1 {
		t.Fatalf("calls %v: the request is the file's, no retry", compose.calls)
	}
	if got := compose.creates[0].Services["web"]; !reflect.DeepEqual(got.Devices, []types.DeviceMapping{card0}) || len(got.Gpus) != 0 {
		t.Fatalf("compose got devices %+v gpus %+v, want exactly the file's card 0", got.Devices, got.Gpus)
	}

	if got := load(false).Services["web"].Devices; len(got) != 0 {
		t.Fatalf("switch off: devices %+v, want both dropped as before", got)
	}
}

func TestKeepsDevice(t *testing.T) {
	on, off := gpuSvc(true, nil), gpuSvc(false, nil)
	dev := func(src, dst string) types.DeviceMapping { return types.DeviceMapping{Source: src, Target: dst} }
	for name, tc := range map[string]struct {
		s    types.ServiceConfig
		d    types.DeviceMapping
		want bool
	}{
		"CDI card, asks":            {on, dev("nvidia.com/gpu=0", "nvidia.com/gpu=0"), true},
		"CDI all, asks":             {on, dev("nvidia.com/gpu=all", "nvidia.com/gpu=all"), true},
		"CDI card, does not ask":    {off, dev("nvidia.com/gpu=0", "nvidia.com/gpu=0"), false},
		"not a CDI mapping":         {on, dev("nvidia.com/gpu=0", "/dev/x"), false},
		"another prefix":            {on, dev("nvidia.com/gpux=0", "nvidia.com/gpux=0"), false},
		"another brand":             {on, dev("amd.com/gpu=0", "amd.com/gpu=0"), false},
		"missing host path, asks":   {on, dev("/dev/casaos-no-such-device", "/dev/x"), false},
		"existing host path, asks":  {on, dev(os.TempDir(), "/x"), true},
		"existing host path, plain": {off, dev(os.TempDir(), "/x"), true},
	} {
		if got := keepsDevice(tc.s, tc.d); got != tc.want {
			t.Errorf("%s: keepsDevice = %v, want %v", name, got, tc.want)
		}
	}
}
