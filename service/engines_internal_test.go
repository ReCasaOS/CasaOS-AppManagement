package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/docker/api/types/container"
	"gotest.tools/v3/assert"
)

// podmanFiles gives a test its own lists, with apps recorded on Podman.
func podmanFiles(t *testing.T, apps ...string) {
	t.Helper()
	logger.LogInitConsoleOnly()
	dir := t.TempDir()
	wasApps, wasStopped, wasBoot, wasID := PodmanAppsPath, PodmanStoppedPath, podmanBootPath, bootIDPath
	t.Cleanup(func() {
		PodmanAppsPath, PodmanStoppedPath, podmanBootPath, bootIDPath = wasApps, wasStopped, wasBoot, wasID
	})
	PodmanAppsPath, PodmanStoppedPath = filepath.Join(dir, "apps.json"), filepath.Join(dir, "stopped.json")
	podmanBootPath, bootIDPath = filepath.Join(dir, "boot"), filepath.Join(dir, "boot_id")
	for _, app := range apps {
		assert.NilError(t, PodmanApps.Set(app, true))
	}
}

func stacksNamed(names ...string) []api.Stack {
	out := []api.Stack{}
	for _, name := range names {
		out = append(out, api.Stack{ID: name, Name: name})
	}

	return out
}

func namesOf(stacks []api.Stack) []string {
	out := []string{}
	for _, s := range stacks {
		out = append(out, s.ID)
	}
	slices.Sort(out)

	return out
}

func TestPodmansStacksAreListedAndSettled(t *testing.T) {
	podmanFiles(t, "recorded", "moved", "both")

	got := withPodmanStacks(context.Background(), stacksNamed("docker", "moved", "both", "copy"), true,
		func(context.Context, engine.Engine) ([]api.Stack, error) {
			return stacksNamed("recorded", "by-hand", "both", "copy"), nil
		})

	assert.DeepEqual(t, namesOf(got), []string{"both", "by-hand", "copy", "docker", "moved", "recorded"})
	// moved is Docker's now, by-hand was started outside the dashboard, copy has no record: Docker's
	assert.DeepEqual(t, PodmanApps.List(), []string{"both", "by-hand", "recorded"})
}

func TestAPodmanThatDoesNotAnswerLosesNoApp(t *testing.T) {
	podmanFiles(t, "kept", "without-files")
	was := config.AppInfo.AppsPath
	t.Cleanup(func() { config.AppInfo.AppsPath = was })
	config.AppInfo.AppsPath = t.TempDir()
	assert.NilError(t, os.MkdirAll(filepath.Join(config.AppInfo.AppsPath, "kept"), 0o755))
	file := filepath.Join(config.AppInfo.AppsPath, "kept", common.ComposeYAMLFileName)
	assert.NilError(t, os.WriteFile(file, []byte("name: kept"), 0o600))

	got := withPodmanStacks(context.Background(), stacksNamed("docker"), true,
		func(context.Context, engine.Engine) ([]api.Stack, error) { return nil, errors.New("down") })

	assert.DeepEqual(t, namesOf(got), []string{"docker", "kept"})
	assert.Equal(t, got[1].ConfigFiles, file)
	assert.DeepEqual(t, PodmanApps.List(), []string{"kept", "without-files"})
}

func TestTheEngineOfAnInstall(t *testing.T) {
	podmanFiles(t, "on-podman")
	wasList, wasAnswers := ListComposeStacks, podmanAnswers
	t.Cleanup(func() { ListComposeStacks, podmanAnswers = wasList, wasAnswers })
	ListComposeStacks = func(context.Context) ([]api.Stack, error) { return stacksNamed("on-docker", "on-podman"), nil }
	podmanAnswers = func(context.Context) error { return nil }
	ctx := context.Background()
	app := func(name string) *ComposeApp { return &ComposeApp{Name: name} }
	is := func(want engine.Engine, a *ComposeApp, kind string) {
		t.Helper()
		got, err := EngineForInstall(ctx, a, kind)
		assert.NilError(t, err)
		assert.Equal(t, got, want)
	}
	refused := func(want error, a *ComposeApp, kind string) {
		t.Helper()
		_, err := EngineForInstall(ctx, a, kind)
		assert.ErrorIs(t, err, want)
	}

	is(engine.Docker, app("new"), "")
	is(engine.Podman, app("new"), "podman")
	is(engine.Podman, app("on-podman"), "")
	refused(ErrOtherEngine, app("on-podman"), "docker")
	refused(ErrOtherEngine, app("on-docker"), "podman")
	refused(ErrUnknownEngine, app("new"), "lxc")
	// an install that left nothing: the next one starts from Docker again
	assert.NilError(t, PodmanApps.Set("new", true))
	is(engine.Docker, app("new"), "")

	refused(ErrNotOnPodman, &ComposeApp{Name: "built", Services: types.Services{"web": {Name: "web", Build: &types.BuildConfig{Context: "."}}}}, "podman")

	podmanAnswers = func(context.Context) error { return errors.New("down") }
	refused(ErrPodmanMissing, app("new"), "podman")
}

// A Podman that takes the question and never answers holds nobody for long.
func TestAMutePodmanDoesNotHoldDockersApps(t *testing.T) {
	podmanFiles(t)
	was := podmanListTimeout
	t.Cleanup(func() { podmanListTimeout = was })
	podmanListTimeout = 10 * time.Millisecond

	got := withPodmanStacks(context.Background(), stacksNamed("docker"), true,
		func(ctx context.Context, _ engine.Engine) ([]api.Stack, error) { <-ctx.Done(); return nil, ctx.Err() })

	assert.DeepEqual(t, namesOf(got), []string{"docker"})
}

func TestWhatAPersonStoppedIsRecalled(t *testing.T) {
	podmanFiles(t)
	for _, id := range []string{"started-since", "removed", "before-the-boot"} {
		rememberPodmanStopped(id, true)
	}
	is := func(id string, state container.ContainerState) container.Summary {
		return container.Summary{ID: id, State: state}
	}

	recallPodmanStopped(context.Background(), []container.Summary{
		is("started-since", "running"), is("before-the-boot", "exited"), is("unseen", "exited"), is("crashed", "exited"),
	}, func(_ context.Context, id string) (bool, error) { return id == "unseen", nil })

	got := podmanStopped.List()
	slices.Sort(got)
	assert.DeepEqual(t, got, []string{"before-the-boot", "unseen"})
}

// What a virtual machine's Podman 5.7 sent, read as Docker's events.
func TestPodmansEventsReadAsDockers(t *testing.T) {
	now := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)
	at := func() time.Time { now = now.Add(5 * time.Second); return now }
	w := newDockerWatch()
	health, stopped := "", false
	see := func(action, exitCode string) (out []string) {
		for _, a := range w.podmanActions("web", action, podmanAsk{func() string { return health }, func() bool { return stopped }}) {
			for _, p := range w.observe(containerEvent{at: at(), app: "app", container: "web", action: a, exitCode: exitCode}, false) {
				out = append(out, p.eventType.Name)
			}
		}

		return out
	}
	nothing := func(got []string) { t.Helper(); assert.Equal(t, len(got), 0, "%v", got) }

	nothing(see("start", ""))
	// a stop somebody asked for, that the container answered with SIGKILL's code
	stopped = true
	nothing(see("die", "137"))
	stopped = false
	nothing(see("start", ""))
	// a restart asked for: `restart` first
	nothing(see("restart", ""))
	nothing(see("die", "137"))
	nothing(see("start", ""))
	// the same health at every check is one event
	health = "starting"
	nothing(see("health_status", ""))
	health = "unhealthy"
	assert.DeepEqual(t, see("health_status", ""), []string{common.EventTypeAppContainerUnhealthy.Name})
	nothing(see("health_status", ""))
	health = "healthy"
	nothing(see("health_status", ""))
	assert.Assert(t, !w.containers["web"].unhealthy)
	// stopped and started by a person, again and again: no loop, whatever the exit code
	stopped = true
	for range restartsForALoop + 1 {
		nothing(see("die", "0"))
		nothing(see("start", ""))
	}
	stopped = false
	// a quiet container the watch forgot says nothing at its next check
	delete(w.containers, "web")
	nothing(see("health_status", ""))
	assert.Equal(t, len(w.containers), 0)
	nothing(see("start", ""))
	// a crash loop: `restart` after each die; the first start of all counts too
	for i := 1; i <= restartsForALoop; i++ {
		assert.DeepEqual(t, see("die", "3"), []string{common.EventTypeAppContainerDied.Name})
		nothing(see("restart", ""))
		if got := see("start", ""); i < restartsForALoop {
			nothing(got)
		} else {
			assert.DeepEqual(t, got, []string{common.EventTypeAppContainerRestarting.Name})
		}
	}
}

type fakePodman struct {
	policies map[string]container.RestartPolicyMode // of the exited containers, by id
	fails    map[string]int
	started  []string
}

func (f *fakePodman) ContainerList(context.Context, container.ListOptions) ([]container.Summary, error) {
	out := []container.Summary{}
	for id := range f.policies {
		out = append(out, container.Summary{ID: id, Labels: map[string]string{api.ProjectLabel: "app-" + id}})
	}

	return out, nil
}

func (f *fakePodman) ContainerInspect(_ context.Context, id string) (container.InspectResponse, error) {
	return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{
		ID: id, HostConfig: &container.HostConfig{RestartPolicy: container.RestartPolicy{Name: f.policies[id]}},
	}}, nil
}

func (f *fakePodman) ContainerStart(_ context.Context, id string, _ container.StartOptions) error {
	if f.fails[id] > 0 {
		f.fails[id]--
		return errors.New("its folder is not mounted yet")
	}
	f.started = append(f.started, id)
	delete(f.policies, id)

	return nil
}

func TestPodmansAppsStartOnceAfterABoot(t *testing.T) {
	podmanFiles(t, "app")
	was := podmanBootEvery
	t.Cleanup(func() { podmanBootEvery = was })
	podmanBootEvery = 0
	boot := func(id string) { assert.NilError(t, os.WriteFile(bootIDPath, []byte(id), 0o600)) }
	policies := func() map[string]container.RestartPolicyMode {
		return map[string]container.RestartPolicyMode{
			"always": "always", "unless": "unless-stopped", "late": "unless-stopped",
			"stopped": "unless-stopped", "always-stopped": "always", "no": "no", "failure": "on-failure",
		}
	}
	run := func(f *fakePodman) []string {
		startPodmanAppsAfterBoot(context.Background(), func() (podmanContainers, func(), error) { return f, func() {}, nil })
		slices.Sort(f.started)

		return f.started
	}

	// the first time, nothing says why a container is stopped: it stays so
	boot("one")
	assert.Equal(t, len(run(&fakePodman{policies: map[string]container.RestartPolicyMode{"stopped": "unless-stopped", "always-stopped": "always"}})), 0)
	// the service starts again within the same boot
	assert.Equal(t, len(run(&fakePodman{policies: policies()})), 0)
	boot("two")
	assert.DeepEqual(t, run(&fakePodman{policies: policies(), fails: map[string]int{"late": 2}}), []string{"always", "always-stopped", "late", "unless"})
	assert.Equal(t, len(run(&fakePodman{policies: policies()})), 0)
}
