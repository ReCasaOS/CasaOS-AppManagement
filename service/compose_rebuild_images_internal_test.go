package service

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
)

// fakeRebuild stands in for Docker: it notes what a rebuild asked of it, in order.
type fakeRebuild struct {
	buildErr error
	here     map[string]string // image reference -> id, for the images that exist
	calls    []string
	built    *types.Project
}

func (f *fakeRebuild) Build(_ context.Context, project *types.Project, _ []string, _ io.Writer) error {
	f.calls = append(f.calls, "build")
	f.built = project
	return f.buildErr
}

func (f *fakeRebuild) ImageID(_ context.Context, ref string) (string, error) {
	return f.here[ref], nil
}

func (f *fakeRebuild) Tag(_ context.Context, source, target string) error {
	f.calls = append(f.calls, "tag "+source+" "+target)
	return nil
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
	if !reflect.DeepEqual(calls, []string{"build"}) {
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

	app.Services["hermes"] = types.ServiceConfig{Name: "hermes", Build: &types.BuildConfig{Context: dir}}
	if err := app.RebuildImagesRefusal(); err != nil {
		t.Fatalf("sources that are here can be rebuilt, got %v", err)
	}

	// compose also builds from a repository or an archive it fetches itself
	app.Services["hermes"] = types.ServiceConfig{Name: "hermes", Build: &types.BuildConfig{Context: "https://github.com/example/jarvis.git"}}
	if err := app.RebuildImagesRefusal(); err != nil {
		t.Fatalf("a remote context is compose's to fetch, got %v", err)
	}
}
