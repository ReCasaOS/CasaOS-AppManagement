package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"go.uber.org/zap"
)

// The engine of each app. It is kept here and never in the person's compose file, which stays the
// one they wrote. An app in no list runs on Docker, as they all did.

// PodmanAppsPath lists the apps that run on Podman.
var PodmanAppsPath = "/var/lib/casaos/podman-apps.json"

// PodmanApps is the apps that run on Podman. Listing the stacks writes down what the containers
// say (withPodmanStacks), so a list that is lost comes back by itself.
var PodmanApps = &appList{path: &PodmanAppsPath, what: "the list of apps on Podman cannot be read, so every app is taken for one of Docker"}

var (
	// ErrNotOnPodman is an operation ReCasaOS only does with Docker so far.
	ErrNotOnPodman = errors.New("this is not available yet for what runs on Podman")

	// ErrPodmanMissing is an app asked for on a Podman the box does not have.
	ErrPodmanMissing = errors.New("Podman is not on this box, or does not answer")

	ErrUnknownEngine = errors.New("unknown container engine")

	// ErrOtherEngine is an app installed again on another engine than the one that has it.
	ErrOtherEngine = errors.New("this app is already installed on the other container engine: uninstall it there first")
)

// EngineOf is the engine an app runs on.
func EngineOf(app string) engine.Engine {
	if PodmanApps.Has(app) {
		return engine.Podman
	}

	return engine.Docker
}

func (a *ComposeApp) engine() engine.Engine { return EngineOf(a.Name) }

// podmanListTimeout is a variable so a test does not wait.
var podmanListTimeout = engine.ListTimeout

// listOfStacks is stacksOf, given so that a test needs no engine.
type listOfStacks func(ctx context.Context, e engine.Engine) ([]api.Stack, error)

// withPodmanStacks adds Podman's stacks to Docker's and settles PodmanApps on what they say. A
// project in both is the one its record says, Docker's without one. A Podman that does not answer
// says nothing: its apps are then listed from their files, so that none is taken for gone.
func withPodmanStacks(ctx context.Context, docker []api.Stack, here bool, list listOfStacks) []api.Stack {
	recorded := PodmanApps.List()
	if !here && len(recorded) == 0 {
		return docker
	}

	var podman []api.Stack
	err := ErrPodmanMissing
	if here {
		ctx, cancel := context.WithTimeout(ctx, podmanListTimeout)
		podman, err = list(ctx, engine.Podman)
		cancel()
	}
	if err != nil {
		logger.Error("Podman's apps cannot be listed, they are read from their files", zap.Error(err))
		for _, app := range recorded {
			file := filepath.Join(config.AppInfo.AppsPath, app, common.ComposeYAMLFileName)
			if _, err := os.Stat(file); err == nil {
				podman = append(podman, api.Stack{ID: app, Name: app, Status: "unknown", ConfigFiles: file})
			}
		}

		return joinStacks(docker, podman, recorded)
	}

	onDocker, onPodman := stackIDs(docker), stackIDs(podman)
	settled := recorded[:0:0]
	for _, app := range recorded {
		// its containers are Docker's now: somebody moved it
		if onDocker[app] && !onPodman[app] {
			settlePodmanApp(app, false)
			continue
		}
		settled = append(settled, app)
	}
	for app := range onPodman {
		if !onDocker[app] && !slices.Contains(recorded, app) {
			settlePodmanApp(app, true)
			settled = append(settled, app)
		}
	}

	return joinStacks(docker, podman, settled)
}

// joinStacks is every stack once: of a project both engines have, the one of its engine.
func joinStacks(docker, podman []api.Stack, onPodman []string) []api.Stack {
	ofPodman := stackIDs(podman)
	out := make([]api.Stack, 0, len(docker)+len(podman))
	for _, s := range docker {
		if !slices.Contains(onPodman, s.ID) || !ofPodman[s.ID] {
			out = append(out, s)
		}
	}
	for _, s := range podman {
		if slices.Contains(onPodman, s.ID) {
			out = append(out, s)
		}
	}

	return out
}

func stackIDs(stacks []api.Stack) map[string]bool {
	ids := make(map[string]bool, len(stacks))
	for _, s := range stacks {
		ids[s.ID] = true
	}

	return ids
}

func settlePodmanApp(app string, on bool) {
	if err := PodmanApps.Set(app, on); err != nil {
		logger.Error("the engine of an app cannot be written down", zap.Error(err), zap.String("app", app))
	}
}

// EngineForInstall is the engine an app is to be installed on. Asked for none, an app keeps the one
// it has. An app whose containers are on one engine is not installed on the other: the first ones
// would go on running, under nobody.
func EngineForInstall(ctx context.Context, app *ComposeApp, kind string) (engine.Engine, error) {
	stacks, err := ListComposeStacks(ctx)
	if err != nil {
		return engine.Docker, err
	}
	installed := slices.ContainsFunc(stacks, func(s api.Stack) bool { return s.ID == app.Name })

	wanted := engine.Docker
	switch kind {
	case "":
		if installed {
			wanted = app.engine()
		}
	case engine.KindDocker:
		wanted = engine.Docker
	case engine.KindPodman:
		wanted = engine.Podman
	default:
		return engine.Docker, fmt.Errorf("%w: `%s`", ErrUnknownEngine, kind)
	}

	if installed && app.engine() != wanted {
		return engine.Docker, ErrOtherEngine
	}

	if wanted == engine.Podman {
		if err := podmanAnswers(ctx); err != nil {
			return engine.Docker, fmt.Errorf("%w: %w", ErrPodmanMissing, err)
		}
		if pathExists(gitAppFile(app.Name, ".json")) {
			return engine.Docker, fmt.Errorf("`%s` is built from a repository: %w", app.Name, ErrNotOnPodman)
		}
		for _, name := range sortedServiceNames(app.Services) {
			// compose would have Podman build it
			if s := app.Services[name]; s.Build != nil && s.Image == "" {
				return engine.Docker, fmt.Errorf("service `%s` is built on the box: %w", name, ErrNotOnPodman)
			}
		}
	}

	return wanted, nil
}

// podmanAnswers is a variable so tests need no Podman.
var podmanAnswers = func(ctx context.Context) error {
	if !engine.PodmanHere() {
		return os.ErrNotExist
	}
	cli, err := engine.Podman.Client()
	if err != nil {
		return err
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(ctx, engine.ListTimeout)
	defer cancel()
	_, err = cli.Ping(ctx)

	return err
}
