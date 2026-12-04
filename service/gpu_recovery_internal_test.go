package service

import (
	"context"
	"errors"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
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

func TestRecoverGPUAppsOnce(t *testing.T) {
	starts := fakeRecovery(t, recoveryApp(true), "web", inspected(false, "error gathering device information"))
	svc := NewComposeService()
	svc.RecoverGPUApps(context.Background())
	svc.RecoverGPUApps(context.Background())
	if *starts != 1 {
		t.Fatalf("want one Start even though it failed, got %d", *starts)
	}
}

func TestRecoverGPUAppsLeavesPlainApps(t *testing.T) {
	starts := fakeRecovery(t, recoveryApp(false), "web", inspected(false, "error gathering device information"))
	NewComposeService().RecoverGPUApps(context.Background())
	if *starts != 0 {
		t.Fatalf("an app without GPU intent must be left alone, got %d Start", *starts)
	}
}

func TestRecoverGPUAppsLeavesStoppedByUser(t *testing.T) {
	starts := fakeRecovery(t, recoveryApp(true), "web", inspected(false, "error gathering device information"))
	markAppStopped("web")
	NewComposeService().RecoverGPUApps(context.Background())
	if *starts != 0 {
		t.Fatalf("an app the person stopped must be left alone, got %d Start", *starts)
	}
}

func TestRecoverGPUAppsLeavesRunningApps(t *testing.T) {
	starts := fakeRecovery(t, recoveryApp(true), "web", inspected(true, ""))
	NewComposeService().RecoverGPUApps(context.Background())
	if *starts != 0 {
		t.Fatalf("a running app must be left alone, got %d Start", *starts)
	}
}
