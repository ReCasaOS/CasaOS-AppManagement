package service

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
)

// fakeRebuild stands in for Docker: it notes what a rebuild asked of it, in order.
type fakeRebuild struct {
	buildErr error
	here     map[string]string // image reference -> id, for the images that exist
	running  map[string]string // service -> the image its container runs
	tagErr   map[string]error  // the error of a Tag from this source
	calls    []string
	built    *types.Project
	// what the app's containers are once settled, by service: each read takes the next one, the last one stays
	settled []map[string][]api.ContainerSummary
}

func (f *fakeRebuild) Build(_ context.Context, project *types.Project, _ []string, _ io.Writer) error {
	f.calls = append(f.calls, "build")
	f.built = project
	return f.buildErr
}

func (f *fakeRebuild) ImageID(_ context.Context, ref string) (string, error) {
	return f.here[ref], nil
}

func (f *fakeRebuild) RunningImages(context.Context, string) map[string]string {
	return f.running
}

func (f *fakeRebuild) Tag(_ context.Context, source, target string) error {
	f.calls = append(f.calls, "tag "+source+" "+target)
	return f.tagErr[source]
}

func (f *fakeRebuild) Untag(_ context.Context, ref string) error {
	f.calls = append(f.calls, "untag "+ref)
	return nil
}

func builtApp() *ComposeApp {
	return &ComposeApp{Name: "jarvis", Services: types.Services{
		"hermes":  {Name: "hermes", Image: "jarvis-hermes:latest", Build: &types.BuildConfig{Context: "."}},
		"searxng": {Name: "searxng", Image: "searxng/searxng:latest"},
	}}
}

func rebuildOf(t *testing.T, app *ComposeApp, docker *fakeRebuild, compose *fakeCompose) ([]string, error) {
	t.Helper()
	logger.LogInitConsoleOnly()
	setUpWaitTimeout(t, shortestUpWaitTimeout)
	settle, containers := gitSettleDelay, rebuiltContainers
	t.Cleanup(func() { gitSettleDelay, rebuiltContainers = settle, containers })
	gitSettleDelay = 0
	rebuiltContainers = func(context.Context, *ComposeApp) (map[string][]api.ContainerSummary, error) {
		if len(docker.settled) == 0 {
			return nil, nil
		}
		now := docker.settled[0]
		if len(docker.settled) > 1 {
			docker.settled = docker.settled[1:]
		}

		return now, nil
	}

	err := app.rebuildImages(context.Background(), docker, compose, io.Discard)

	return append(docker.calls, compose.calls...), err
}

// The build runs under a provisional tag, so the name the running app uses stays where it
// was until the build is whole.
func TestAFailedBuildTouchesNothing(t *testing.T) {
	failed := errors.New("the Dockerfile does not build")
	calls, err := rebuildOf(t, builtApp(), &fakeRebuild{buildErr: failed, here: map[string]string{"jarvis-hermes:latest": "sha256:old"}}, &fakeCompose{})

	if !errors.Is(err, failed) {
		t.Fatalf("the build's error is the answer, got %v", err)
	}
	if !reflect.DeepEqual(calls, []string{"build", "untag jarvis-hermes:casaos-rebuild-new"}) {
		t.Fatalf("a failed build must tag nothing and recreate nothing, got %v", calls)
	}
}

func TestARebuildSwapsTheImageThenRecreates(t *testing.T) {
	calls, err := rebuildOf(t, builtApp(), &fakeRebuild{here: map[string]string{"jarvis-hermes:latest": "sha256:old"}}, &fakeCompose{})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"build",
		"tag sha256:old jarvis-hermes:casaos-rebuild-previous",
		"tag jarvis-hermes:casaos-rebuild-new jarvis-hermes:latest",
		"untag jarvis-hermes:casaos-rebuild-new",
		"untag jarvis-hermes:casaos-rebuild-previous",
		"create", "start",
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("got  %v\nwant %v", calls, want)
	}
}

func TestARebuildThatWillNotStartPutsTheOldImageBack(t *testing.T) {
	wontStart := errors.New("the new image exits at once")
	docker := &fakeRebuild{here: map[string]string{"jarvis-hermes:latest": "sha256:old"}}
	compose := &fakeCompose{createErrs: []error{wontStart}}

	_, err := rebuildOf(t, builtApp(), docker, compose)

	if !errors.Is(err, wontStart) {
		t.Fatalf("the failure of the new image is the answer, got %v", err)
	}
	want := []string{
		"build",
		"tag sha256:old jarvis-hermes:casaos-rebuild-previous",
		"tag jarvis-hermes:casaos-rebuild-new jarvis-hermes:latest",
		"tag jarvis-hermes:casaos-rebuild-previous jarvis-hermes:latest",
		"untag jarvis-hermes:casaos-rebuild-new",
		"untag jarvis-hermes:casaos-rebuild-previous",
	}
	if !reflect.DeepEqual(docker.calls, want) {
		t.Fatalf("got  %v\nwant %v", docker.calls, want)
	}
	if len(compose.creates) != 2 {
		t.Fatalf("the old image must be brought up again, got %d creates", len(compose.creates))
	}
}

// compose's own wait sees a container in a restart loop as running: the app is judged
// once settled, before the previous image loses its last name.
func TestARebuildThatCrashLoopsPutsTheOldImageBack(t *testing.T) {
	docker := &fakeRebuild{
		here:    map[string]string{"jarvis-hermes:latest": "sha256:old"},
		settled: []map[string][]api.ContainerSummary{{"hermes": {{Name: "hermes", State: "restarting"}}}},
	}
	compose := &fakeCompose{}

	_, err := rebuildOf(t, builtApp(), docker, compose)

	if err == nil {
		t.Fatal("a built service that restarts in a loop is a failed rebuild")
	}
	if docker.calls[3] != "tag jarvis-hermes:casaos-rebuild-previous jarvis-hermes:latest" || len(compose.creates) != 2 {
		t.Fatalf("the old image must be put back and brought up, got %v and %d creates", docker.calls, len(compose.creates))
	}
}

// An app with a one-shot container never satisfies compose's wait. Its rebuild worked.
func TestARebuildWhoseStartIsOnlyNotConfirmedIsKept(t *testing.T) {
	docker := &fakeRebuild{here: map[string]string{"jarvis-hermes:latest": "sha256:old"}}
	compose := &fakeCompose{startBlocks: true}

	_, err := rebuildOf(t, builtApp(), docker, compose)
	if err != nil {
		t.Fatalf("a start that only ran out of time is no failed rebuild, got %v", err)
	}
	if len(compose.creates) != 1 {
		t.Fatalf("nothing is rolled back, got %d creates", len(compose.creates))
	}
}

// A build of several services that fails half-way has tagged some of them already.
func TestAFailedBuildLeavesNoProvisionalTag(t *testing.T) {
	calls, _ := rebuildOf(t, builtApp(), &fakeRebuild{buildErr: errors.New("half-way")}, &fakeCompose{})

	if !reflect.DeepEqual(calls, []string{"build", "untag jarvis-hermes:casaos-rebuild-new"}) {
		t.Fatalf("got %v", calls)
	}
}

// compose writes a build's progress and its output from two goroutines.
func TestTheLogTailTakesWritersAtOnce(t *testing.T) {
	tail := &tailWriter{keep: 8}
	var writers sync.WaitGroup
	for range 4 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for range 200 {
				_, _ = tail.Write([]byte("abcdefghij"))
			}
		}()
	}
	writers.Wait()

	if got := tail.String(); len(got) != 8 {
		t.Fatalf("the tail keeps its last 8 bytes, got %q", got)
	}
}

// A build made by hand moved the tag without recreating anything: going back is to what
// the container runs, not to an image that never ran.
func TestARebuildGoesBackToTheImageTheContainerRuns(t *testing.T) {
	docker := &fakeRebuild{
		here:    map[string]string{"jarvis-hermes:latest": "sha256:built-by-hand"},
		running: map[string]string{"hermes": "sha256:ran"},
	}

	if _, err := rebuildOf(t, builtApp(), docker, &fakeCompose{}); err != nil {
		t.Fatal(err)
	}
	if docker.calls[1] != "tag sha256:ran jarvis-hermes:casaos-rebuild-previous" {
		t.Fatalf("the image kept aside is the one that ran, got %v", docker.calls)
	}
}

// The provisional tag is then the only name the previous image has left.
func TestAPreviousImageThatCouldNotBePutBackKeepsItsTag(t *testing.T) {
	docker := &fakeRebuild{
		here:   map[string]string{"jarvis-hermes:latest": "sha256:old"},
		tagErr: map[string]error{"jarvis-hermes:casaos-rebuild-previous": errors.New("the daemon refused")},
	}

	_, err := rebuildOf(t, builtApp(), docker, &fakeCompose{createErrs: []error{errors.New("will not start")}})
	if err == nil {
		t.Fatal("the rebuild failed")
	}
	for _, call := range docker.calls {
		if call == "untag jarvis-hermes:casaos-rebuild-previous" {
			t.Fatalf("the previous image must keep its last name, got %v", docker.calls)
		}
	}
}

func TestTheBuildTagsNoOtherName(t *testing.T) {
	app := builtApp()
	service := app.Services["hermes"]
	service.Build = &types.BuildConfig{Context: ".", Tags: []string{"jarvis-hermes:latest"}}
	app.Services["hermes"] = service
	docker := &fakeRebuild{}

	if _, err := rebuildOf(t, app, docker, &fakeCompose{}); err != nil {
		t.Fatal(err)
	}
	if tags := docker.built.Services["hermes"].Build.Tags; len(tags) != 0 {
		t.Fatalf("a build.tags entry may be the name the app runs, got %v", tags)
	}
	if len(app.Services["hermes"].Build.Tags) != 1 {
		t.Fatal("the app itself keeps its tags")
	}
}

// No registry holds a built image: pull_policy always would have compose look for one.
func TestARebuiltServiceIsStartedFromTheLocalImage(t *testing.T) {
	app := builtApp()
	service := app.Services["hermes"]
	service.PullPolicy = types.PullPolicyAlways
	app.Services["hermes"] = service
	compose := &fakeCompose{}

	if _, err := rebuildOf(t, app, &fakeRebuild{}, compose); err != nil {
		t.Fatal(err)
	}
	if got := compose.created.Services["hermes"].PullPolicy; got != types.PullPolicyNever {
		t.Fatalf("started with pull_policy %q", got)
	}
	if got := compose.created.Services["searxng"].PullPolicy; got != "" {
		t.Fatalf("a pulled service keeps its policy, got %q", got)
	}
	if app.Services["hermes"].PullPolicy != types.PullPolicyAlways {
		t.Fatal("the app itself keeps its policy")
	}
}

func TestAFirstBuildHasNothingToGoBackTo(t *testing.T) {
	calls, err := rebuildOf(t, builtApp(), &fakeRebuild{}, &fakeCompose{})
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		"build",
		"tag jarvis-hermes:casaos-rebuild-new jarvis-hermes:latest",
		"untag jarvis-hermes:casaos-rebuild-new",
		"create", "start",
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("got  %v\nwant %v", calls, want)
	}
}

func TestABuiltServiceWithoutImageUsesComposesName(t *testing.T) {
	app := &ComposeApp{Name: "jarvis", Services: types.Services{
		"voix": {Name: "voix", Build: &types.BuildConfig{Context: "."}},
	}}
	docker := &fakeRebuild{}

	if _, err := rebuildOf(t, app, docker, &fakeCompose{}); err != nil {
		t.Fatal(err)
	}
	if docker.calls[1] != "tag jarvis-voix:casaos-rebuild-new jarvis-voix" {
		t.Fatalf("compose names such an image <app>-<service>, got %v", docker.calls)
	}
}

func TestTheBuildRunsUnderTheProvisionalTag(t *testing.T) {
	app := builtApp()
	docker := &fakeRebuild{}

	if _, err := rebuildOf(t, app, docker, &fakeCompose{}); err != nil {
		t.Fatal(err)
	}
	if got := docker.built.Services["hermes"].Image; got != "jarvis-hermes:casaos-rebuild-new" {
		t.Fatalf("built under %q", got)
	}
	if got := docker.built.Services["searxng"].Image; got != "searxng/searxng:latest" {
		t.Fatalf("a pulled service keeps its image, got %q", got)
	}
	if got := app.Services["hermes"].Image; got != "jarvis-hermes:latest" {
		t.Fatalf("the app itself must keep its image name, got %q", got)
	}
}

func TestWhatARebuildRefuses(t *testing.T) {
	pulled := &ComposeApp{Name: "nextcloud", Services: types.Services{"web": {Name: "web", Image: "nextcloud:30"}}}
	if err := pulled.RebuildImagesRefusal(); !errors.Is(err, ErrRebuildNothingBuilt) {
		t.Fatalf("an app with no build section has nothing to rebuild, got %v", err)
	}
	if BuiltHere(pulled) {
		t.Fatal("an app with no build section is not built here")
	}

	dir := t.TempDir()
	app := &ComposeApp{Name: "jarvis", Services: types.Services{
		"hermes": {Name: "hermes", Build: &types.BuildConfig{Context: filepath.Join(dir, "gone")}},
	}}
	if !BuiltHere(app) {
		t.Fatal("an app with a build section is built here")
	}
	var noSources ErrRebuildNoSources
	if err := app.RebuildImagesRefusal(); !errors.As(err, &noSources) || noSources.Service != "hermes" {
		t.Fatalf("a build context that is not on the box is refused by name, got %v", err)
	}

	// a file is not a folder to build from
	file := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	app.Services["hermes"] = types.ServiceConfig{Name: "hermes", Build: &types.BuildConfig{Context: file}}
	if err := app.RebuildImagesRefusal(); !errors.As(err, &noSources) {
		t.Fatalf("got %v", err)
	}

	// the folder of an app installed from the dashboard: there, with no Dockerfile in it
	app.Services["hermes"] = types.ServiceConfig{Name: "hermes", Build: &types.BuildConfig{Context: t.TempDir()}}
	if err := app.RebuildImagesRefusal(); !errors.As(err, &noSources) {
		t.Fatalf("a folder without its Dockerfile is no source, got %v", err)
	}
	app.Services["hermes"] = types.ServiceConfig{Name: "hermes", Build: &types.BuildConfig{Context: t.TempDir(), DockerfileInline: "FROM busybox"}}
	if err := app.RebuildImagesRefusal(); err != nil {
		t.Fatalf("a Dockerfile written in the compose file needs none on disk, got %v", err)
	}

	app.Services["hermes"] = types.ServiceConfig{Name: "hermes", Build: &types.BuildConfig{Context: dir}}
	if err := app.RebuildImagesRefusal(); err != nil {
		t.Fatalf("sources that are here can be rebuilt, got %v", err)
	}

	app.Services["hermes"] = types.ServiceConfig{Name: "hermes", Image: "jarvis@sha256:" + strings.Repeat("a", 64), Build: &types.BuildConfig{Context: dir}}
	if err := app.RebuildImagesRefusal(); !errors.Is(err, ErrRebuildPinnedImage) {
		t.Fatalf("a digest cannot be rebuilt, got %v", err)
	}

	// compose also builds from a repository or an archive it fetches itself
	app.Services["hermes"] = types.ServiceConfig{Name: "hermes", Build: &types.BuildConfig{Context: "https://github.com/example/jarvis.git"}}
	if err := app.RebuildImagesRefusal(); err != nil {
		t.Fatalf("a remote context is compose's to fetch, got %v", err)
	}
}
