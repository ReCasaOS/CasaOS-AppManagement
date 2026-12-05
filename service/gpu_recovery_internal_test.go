package service

import (
	"context"
	"errors"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	dockertypes "github.com/docker/docker/api/types"
)

func inspected(running bool, errText string) dockertypes.ContainerJSON {
	return dockertypes.ContainerJSON{ContainerJSONBase: &dockertypes.ContainerJSONBase{
		State: &dockertypes.ContainerState{Running: running, Error: errText},
	}}
}

func TestGPUStartFailed(t *testing.T) {
	if !gpuStartFailed(inspected(false, "error gathering device information")) {
		t.Fatal("a container Docker could not start must count")
	}
	if gpuStartFailed(inspected(false, "")) {
		t.Fatal("a container stopped by the person must not count")
	}
	if gpuStartFailed(inspected(true, "")) {
		t.Fatal("a running container must not count")
	}
	if gpuStartFailed(dockertypes.ContainerJSON{}) {
		t.Fatal("an empty inspection must not count")
	}
}

// fakeRecovery replaces the seams: one app named name, its containers failing or not.
func fakeRecovery(t *testing.T, app *ComposeApp, name string, c dockertypes.ContainerJSON) *int {
	t.Helper()
	logger.LogInitConsoleOnly()
	setRuntimePathForTest(t)
	oldL, oldI, oldS := gpuRecoveryList, gpuRecoveryInspect, gpuRecoveryStart
	t.Cleanup(func() { gpuRecoveryList, gpuRecoveryInspect, gpuRecoveryStart = oldL, oldI, oldS })
	starts := 0
	gpuRecoveryList = func(context.Context, *ComposeService) (map[string]*ComposeApp, error) {
		return map[string]*ComposeApp{name: app, "gone": nil}, nil
	}
	gpuRecoveryInspect = func(context.Context, *ComposeApp) ([]dockertypes.ContainerJSON, error) {
		return []dockertypes.ContainerJSON{c}, nil
	}
	gpuRecoveryStart = func(context.Context, *ComposeApp) error { starts++; return errors.New("start failed") }
	return &starts
}

func recoveryApp(want bool) *ComposeApp {
	return &ComposeApp{Services: types.Services{"web": gpuSvc(want, nil)}}
}

func storageDoneService() *ComposeService {
	svc := NewComposeService()
	svc._recoveryDone.Store(true)
	return svc
}

func TestRecoverGPUAppsOnce(t *testing.T) {
	starts := fakeRecovery(t, recoveryApp(true), "web", inspected(false, "error gathering device information"))
	svc := storageDoneService()
	svc.RecoverGPUApps(context.Background())
	svc.RecoverGPUApps(context.Background())
	if *starts != 1 {
		t.Fatalf("want one Start even though it failed, got %d", *starts)
	}
}

func TestRecoverGPUAppsLeavesPlainApps(t *testing.T) {
	starts := fakeRecovery(t, recoveryApp(false), "web", inspected(false, "error gathering device information"))
	storageDoneService().RecoverGPUApps(context.Background())
	if *starts != 0 {
		t.Fatalf("an app without GPU intent must be left alone, got %d Start", *starts)
	}
}

func TestRecoverGPUAppsLeavesStoppedByUser(t *testing.T) {
	starts := fakeRecovery(t, recoveryApp(true), "web", inspected(false, "error gathering device information"))
	markAppStopped("web")
	storageDoneService().RecoverGPUApps(context.Background())
	if *starts != 0 {
		t.Fatalf("an app the person stopped must be left alone, got %d Start", *starts)
	}
}

func TestRecoverGPUAppsLeavesRunningApps(t *testing.T) {
	starts := fakeRecovery(t, recoveryApp(true), "web", inspected(true, ""))
	storageDoneService().RecoverGPUApps(context.Background())
	if *starts != 0 {
		t.Fatalf("a running app must be left alone, got %d Start", *starts)
	}
}

func TestRecoverGPUAppsWaitsForStoragePass(t *testing.T) {
	starts := fakeRecovery(t, recoveryApp(true), "web", inspected(false, "error gathering device information"))
	svc := NewComposeService() // storage pass not done
	svc.RecoverGPUApps(context.Background())
	if *starts != 0 {
		t.Fatalf("nothing may start while the storage pass holds apps back, got %d", *starts)
	}
	svc._recoveryDone.Store(true)
	svc.RecoverGPUApps(context.Background())
	if *starts != 1 {
		t.Fatalf("want one Start once the storage pass is done, got %d", *starts)
	}
}

func TestRecoverGPUAppsSkipsAppStartedByStoragePass(t *testing.T) {
	starts := fakeRecovery(t, recoveryApp(true), "web", inspected(false, "error gathering device information"))
	svc := storageDoneService()
	svc.markGPUAttempt("web") // what the storage pass does before it starts the app
	svc.RecoverGPUApps(context.Background())
	if *starts != 0 {
		t.Fatalf("an app the storage pass started must not be started again, got %d", *starts)
	}
}

func TestRecoverGPUAppsEndsAfterCompletePass(t *testing.T) {
	fakeRecovery(t, recoveryApp(true), "web", inspected(true, ""))
	lists := 0
	gpuRecoveryList = func(context.Context, *ComposeService) (map[string]*ComposeApp, error) {
		lists++
		return map[string]*ComposeApp{"web": recoveryApp(true)}, nil
	}
	svc := storageDoneService()
	svc.RecoverGPUApps(context.Background())
	svc.RecoverGPUApps(context.Background())
	if lists != 1 {
		t.Fatalf("a complete pass must be the last, listed %d times", lists)
	}
}

func TestRecoverGPUAppsRetriesAfterError(t *testing.T) {
	fakeRecovery(t, recoveryApp(true), "web", inspected(true, ""))
	inspects := 0
	gpuRecoveryInspect = func(context.Context, *ComposeApp) ([]dockertypes.ContainerJSON, error) {
		inspects++
		return nil, errors.New("docker down")
	}
	svc := storageDoneService()
	svc.RecoverGPUApps(context.Background())
	svc.RecoverGPUApps(context.Background())
	if inspects != 2 {
		t.Fatalf("an inspect error must leave the pass to retry, inspected %d times", inspects)
	}
}

// The attempt is recorded before the start, which can outlast the 15 s cron period: a pass
// during it must find the app already tried.
func TestRecoverGPUAppsMarksBeforeStart(t *testing.T) {
	fakeRecovery(t, recoveryApp(true), "web", inspected(false, "error gathering device information"))
	svc := storageDoneService()
	marked := false
	gpuRecoveryStart = func(context.Context, *ComposeApp) error {
		marked = svc.gpuAttempted("web")
		return nil
	}
	svc.RecoverGPUApps(context.Background())
	if !marked {
		t.Fatal("the attempt must be recorded before the start")
	}
}

func TestServiceContainerIDs(t *testing.T) {
	app := &ComposeApp{Services: types.Services{"gpu": gpuSvc(true, nil), "plain": gpuSvc(false, nil)}}
	got := serviceContainerIDs(app, []api.ContainerSummary{{ID: "a", Service: "gpu"}, {ID: "b", Service: "plain"}, {ID: "c", Service: "other"}})
	if len(got) != 2 || len(got["gpu"]) != 1 || got["gpu"][0] != "a" || len(got["plain"]) != 1 || got["plain"][0] != "b" {
		t.Fatalf("want the containers of the app's services, by service, got %v", got)
	}
	if got := serviceContainerIDs(app, nil); len(got) != 0 {
		t.Fatalf("no container must give none, got %v", got)
	}
}

func TestGPUPassNeverRunsInsideStorageLoop(t *testing.T) {
	failed := inspected(false, "error gathering device information")
	logger.LogInitConsoleOnly()
	setRuntimePathForTest(t)
	oldL, oldI, oldS, oldC := gpuRecoveryList, gpuRecoveryInspect, gpuRecoveryStart, recoveryContainerStates
	t.Cleanup(func() {
		gpuRecoveryList, gpuRecoveryInspect, gpuRecoveryStart, recoveryContainerStates = oldL, oldI, oldS, oldC
	})
	svc := NewComposeService()
	gpuRecoveryList = func(context.Context, *ComposeService) (map[string]*ComposeApp, error) {
		return map[string]*ComposeApp{"a": recoveryApp(true), "b": recoveryApp(true)}, nil
	}
	gpuRecoveryInspect = func(context.Context, *ComposeApp) ([]dockertypes.ContainerJSON, error) {
		return []dockertypes.ContainerJSON{failed}, nil
	}
	recoveryContainerStates = func(*ComposeService, context.Context, string) ([]string, error) {
		return []string{"exited"}, nil
	}
	starts := 0
	gpuRecoveryStart = func(ctx context.Context, _ *ComposeApp) error {
		starts++
		svc.RecoverGPUApps(ctx) // next cron tick while the storage loop is still starting apps
		return nil
	}

	svc.recoverStorageBlockedApps(context.Background())
	if starts != 2 {
		t.Fatalf("each app must be started once, by the storage pass only, got %d starts", starts)
	}
	svc.recoverStorageBlockedApps(context.Background()) // an overlapping tick finds it done
	svc.RecoverGPUApps(context.Background())
	if starts != 2 {
		t.Fatalf("no app may be started again afterwards, got %d starts", starts)
	}
}

func TestRecoverGPUAppsLeavesAppCreatedWithoutAReservedCard(t *testing.T) {
	stubDetectGPU(t, onlyCardReserved)
	starts := fakeRecovery(t, recoveryApp(true), "web", inspected(true, ""))
	storageDoneService().RecoverGPUApps(context.Background())
	if *starts != 0 {
		t.Fatalf("an app running without the reserved card must be left alone, got %d Start", *starts)
	}
}
