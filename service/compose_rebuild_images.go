package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/flags"
	"github.com/docker/compose/v5/cmd/display"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/pkg/compose"
	"github.com/moby/moby/client"
	"go.uber.org/zap"
)

// An app whose images come from a build section is left out of every update (see
// pulledServiceNames): no registry holds them. A rebuild is its update: the sources that
// are on the box are built again, on base images pulled afresh, and the containers are
// recreated on the result. It fetches no new source; a git app has its own deployments.

var (
	ErrRebuildNothingBuilt = errors.New("no image of this app is built on this box: there is nothing to rebuild")
	ErrRebuildGitApp       = errors.New("this app is deployed from a git repository: deploy it from its Repository tab")
	ErrRebuildPinnedImage  = errors.New("a built service names its image by digest, which a build cannot replace")
)

// ErrRebuildNoSources is a build context that is not a folder of this box.
type ErrRebuildNoSources struct{ Service, Context string }

func (e ErrRebuildNoSources) Error() string {
	return fmt.Sprintf("the sources of service `%s` are not on this box: `%s` is not a folder with its Dockerfile", e.Service, e.Context)
}

// rebuildLogTail is how much of the end of a build's output goes in the error the card shows.
const rebuildLogTail = 600

// rebuildRuntime is what a rebuild needs of Docker. An interface, so a test can read back
// what was asked.
type rebuildRuntime interface {
	// Build builds services of project under the image names project gives them, pulling their base images.
	Build(ctx context.Context, project *types.Project, services []string, out io.Writer) error
	// RunningImages is the image each service of app runs, by service: what a container was
	// created from, not where its tag points now, which a build made by hand may have moved.
	RunningImages(ctx context.Context, app string) map[string]string
	// ImageID is the image ref points at, "" when there is none.
	ImageID(ctx context.Context, ref string) (string, error)
	Tag(ctx context.Context, source, target string) error
	// Untag removes the name alone: the image stays while anything else names or runs it.
	Untag(ctx context.Context, ref string) error
}

var rebuildDocker rebuildRuntime = composeRebuildRuntime{}

// BuiltHere says whether a rebuild is this app's update: a service has a build section,
// and no git repository deploys the app.
func BuiltHere(a *ComposeApp) bool {
	return len(builtServiceNames(a.Services)) > 0 && !isGitApp(a.Name)
}

func isGitApp(app string) bool {
	_, err := loadGitApp(app)
	return err == nil
}

// RebuildImagesRefusal is why the app cannot be rebuilt, nil when it can. Nothing is touched
// before it answers.
func (a *ComposeApp) RebuildImagesRefusal() error {
	if isGitApp(a.Name) {
		return ErrRebuildGitApp
	}

	built := builtServiceNames(a.Services)
	if len(built) == 0 {
		return ErrRebuildNothingBuilt
	}

	for _, name := range built {
		// refused now rather than after a whole build: Docker tags no image under a digest
		if named, err := reference.ParseNormalizedNamed(a.Services[name].Image); err == nil {
			if _, pinned := named.(reference.Digested); pinned {
				return ErrRebuildPinnedImage
			}
		}

		build := a.Services[name].Build
		buildContext := build.Context
		// a repository or an archive is compose's to fetch
		if strings.Contains(buildContext, "://") || strings.HasPrefix(buildContext, "git@") {
			continue
		}
		dir := buildContext
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(a.WorkingDir, dir)
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			return ErrRebuildNoSources{Service: name, Context: dir}
		}
		// an app installed from the dashboard keeps its compose file alone in its folder:
		// the folder is there, the Dockerfile is not
		if build.DockerfileInline != "" {
			continue
		}
		dockerfile := build.Dockerfile
		if dockerfile == "" {
			dockerfile = "Dockerfile"
		}
		if !filepath.IsAbs(dockerfile) {
			dockerfile = filepath.Join(dir, dockerfile)
		}
		if info, err := os.Stat(dockerfile); err != nil || info.IsDir() {
			return ErrRebuildNoSources{Service: name, Context: dir}
		}
	}

	return nil
}

// RebuildImages starts the rebuild and returns: its outcome is the app:update-* events, which
// carry the properties of ctx.
func (a *ComposeApp) RebuildImages(ctx context.Context) error {
	end, err := Begin(a.Name, "update")
	if err != nil {
		return err
	}

	if err := a.RebuildImagesRefusal(); err != nil {
		end()
		return err
	}

	service, dockerClient, err := applyDocker()
	if err != nil {
		end()
		return err
	}

	common.SetProperties(ctx, map[string]string{common.PropertyTypeAppName.Name: a.Name})

	go func() {
		defer end()
		defer dockerClient.Close()

		go publishEvent(ctx, common.EventTypeAppUpdateBegin, nil)
		defer publishEvent(ctx, common.EventTypeAppUpdateEnd, nil)

		before := mainImage(a)
		out := &tailWriter{keep: rebuildLogTail}
		// the card on the dashboard follows the build step by step
		steps := newBuildProgress(func(properties map[string]string) {
			go publishEvent(ctx, common.EventTypeAppInstallProgress, properties)
		})
		if err := a.rebuildImages(ctx, rebuildDocker, service, io.MultiWriter(out, steps, os.Stderr)); err != nil {
			logger.Error("failed to rebuild compose app", zap.Error(err), zap.String("name", a.Name))

			message := err.Error()
			if tail := strings.TrimSpace(out.String()); tail != "" {
				message += "\n" + tail
			}
			go publishEvent(ctx, common.EventTypeAppUpdateError, map[string]string{
				common.PropertyTypeMessage.Name: message,
			})
			return
		}
		// what the dashboard reloads the grid on, as after any update that replaced what the app runs
		common.SetProperties(ctx, map[string]string{common.PropertyTypeAppUpdated.Name: "true"})
		RecordAppEvent(a.Name, "updated", before, mainImage(a), "images rebuilt on this box")
	}()

	return nil
}

// rebuildImages builds, swaps the images in, and recreates the containers. A build that fails
// leaves the app as it runs; containers that will not start get the previous images back.
func (a *ComposeApp) rebuildImages(ctx context.Context, docker rebuildRuntime, compose composeCreateStarter, out io.Writer) error {
	// the build runs under a provisional tag, never under the name the running app uses:
	// a build that fails half-way leaves that name where it was
	project := types.Project(*a)
	project.Services = maps.Clone(a.Services)

	built := builtServiceNames(a.Services)
	running := docker.RunningImages(ctx, a.Name)
	fresh := map[string]string{} // image name the app uses -> provisional tag
	ran := map[string]string{}   // image name -> the image its container runs, "" without one
	targets := []string{}        // in service order
	for _, name := range built {
		service := project.Services[name]
		target := api.GetImageNameOrDefault(service, a.Name)
		tag, err := rebuildTag(target, "new")
		if err != nil {
			return err
		}
		if _, seen := fresh[target]; !seen {
			targets = append(targets, target)
		}
		fresh[target] = tag
		if _, seen := ran[target]; !seen {
			ran[target] = running[name]
		}
		service.Image = tag
		// and under no other name: a build.tags entry may be the very name the app runs
		build := *service.Build
		build.Tags = nil
		service.Build = &build
		project.Services[name] = service
	}

	previous := map[string]string{} // image name -> the tag its previous image is kept under
	lost := map[string]bool{}       // image names whose previous image could not be put back
	defer func() {
		for _, target := range targets {
			_ = docker.Untag(ctx, fresh[target])
			// kept when it is the only name the previous image has left
			if tag, kept := previous[target]; kept && !lost[target] {
				_ = docker.Untag(ctx, tag)
			}
		}
	}()
	if err := docker.Build(ctx, &project, built, out); err != nil {
		return err
	}

	putBack := func() {
		for target, tag := range previous {
			if err := docker.Tag(ctx, tag, target); err != nil {
				lost[target] = true
				logger.Error("failed to put the previous image back: it stays under its provisional tag", zap.Error(err), zap.String("image", target), zap.String("tag", tag))
			}
		}
	}

	for _, target := range targets {
		id := ran[target]
		if id == "" {
			var err error
			if id, err = docker.ImageID(ctx, target); err != nil {
				putBack()
				return err
			}
		}
		if id != "" {
			tag, err := rebuildTag(target, "previous")
			if err == nil {
				err = docker.Tag(ctx, id, tag)
			}
			if err != nil {
				putBack()
				return err
			}
			previous[target] = tag
		}
		if err := docker.Tag(ctx, fresh[target], target); err != nil {
			putBack()
			return err
		}
	}

	// in line, as every step after the images: see PublishInstallStep
	PublishInstallStep(ctx, InstallStepStart)

	// started from the images just tagged, whatever the service's pull_policy: no registry
	// holds them, and `always` would have compose look for one
	local := a.withBuiltNeverPulled()
	err := local.startRebuilt(ctx, compose)
	if err != nil && len(previous) > 0 {
		putBack()
		if again := local.upWithCheckRequire(ctx, compose, false); again != nil {
			logger.Error("failed to start the app again on its previous images", zap.Error(again), zap.String("name", a.Name))
		}
	}

	return err
}

// withBuiltNeverPulled is the app with its built services started from the local image
// alone. pull_policy is no part of what compose compares to recreate a container.
func (a *ComposeApp) withBuiltNeverPulled() *ComposeApp {
	local := *a
	local.Services = maps.Clone(a.Services)
	for _, name := range builtServiceNames(a.Services) {
		service := local.Services[name]
		service.PullPolicy = types.PullPolicyNever
		local.Services[name] = service
	}

	return &local
}

// rebuiltContainers is the app's containers by service, a variable so a test gives its own.
var rebuiltContainers = func(ctx context.Context, a *ComposeApp) (map[string][]api.ContainerSummary, error) {
	return a.Containers(ctx)
}

// startRebuilt brings the app up on the images its names now point at, and judges it as a
// git deployment is judged (composeGitRuntime.Start). A wait that only ran out of time is
// no failure: an app with a one-shot container never satisfies it. A built service whose
// container restarts, exited with an error or is unhealthy once settled is one: compose's
// wait sees a crash loop as running.
func (a *ComposeApp) startRebuilt(ctx context.Context, compose composeCreateStarter) error {
	if err := a.upWithCheckRequire(ctx, compose, false); err != nil && !errors.Is(err, errUpNotConfirmed) {
		return err
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(gitSettleDelay):
	}

	containers, err := rebuiltContainers(ctx, a)
	if err != nil {
		return err
	}

	return failedBuiltContainer(containers, builtServiceNames(a.Services))
}

// rebuildTag is where a rebuild keeps an image aside: the repository of the name compose
// uses, tagged casaos-rebuild- and suffix.
func rebuildTag(image, suffix string) (string, error) {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return "", err
	}

	return reference.FamiliarName(named) + ":casaos-rebuild-" + suffix, nil
}

// tailWriter keeps the last keep bytes written to it. Locked: compose writes a build's
// progress and its output from two goroutines.
type tailWriter struct {
	keep int
	mu   sync.Mutex
	buf  bytes.Buffer
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.buf.Write(p)
	if extra := w.buf.Len() - w.keep; extra > 0 {
		w.buf.Next(extra)
	}

	return len(p), nil
}

func (w *tailWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.buf.String()
}

type composeRebuildRuntime struct{}

func (composeRebuildRuntime) Build(ctx context.Context, project *types.Project, services []string, out io.Writer) error {
	// the build log goes where the caller says, as a git app's does (git_runtime.go)
	dockerCli, err := command.NewDockerCli(command.WithOutputStream(out), command.WithErrorStream(out))
	if err != nil {
		return err
	}
	if err := dockerCli.Initialize(&flags.ClientOptions{}); err != nil {
		return err
	}
	defer dockerCli.Client().Close()

	backend, err := compose.NewComposeService(dockerCli, compose.WithEventProcessor(display.Plain(out)))
	if err != nil {
		return err
	}

	return backend.Build(ctx, project, api.BuildOptions{Services: services, Pull: true, Progress: "plain", Out: out})
}

func (composeRebuildRuntime) RunningImages(ctx context.Context, app string) map[string]string {
	running := map[string]string{}

	_, dockerClient, err := apiService()
	if err != nil {
		return running
	}
	defer dockerClient.Close()

	listed, err := dockerClient.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", api.ProjectLabel+"="+app),
	})
	if err != nil {
		return running
	}
	for _, c := range listed.Items {
		if service := c.Labels[api.ServiceLabel]; service != "" && c.ImageID != "" {
			running[service] = c.ImageID
		}
	}

	return running
}

func (composeRebuildRuntime) ImageID(ctx context.Context, ref string) (string, error) {
	_, dockerClient, err := apiService()
	if err != nil {
		return "", err
	}
	defer dockerClient.Close()

	inspected, err := dockerClient.ImageInspect(ctx, ref)
	if cerrdefs.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}

	return inspected.ID, nil
}

func (composeRebuildRuntime) Tag(ctx context.Context, source, target string) error {
	_, dockerClient, err := apiService()
	if err != nil {
		return err
	}
	defer dockerClient.Close()

	_, err = dockerClient.ImageTag(ctx, client.ImageTagOptions{Source: source, Target: target})

	return err
}

func (composeRebuildRuntime) Untag(ctx context.Context, ref string) error {
	_, dockerClient, err := apiService()
	if err != nil {
		return err
	}
	defer dockerClient.Close()

	// by name, without force: a name is removed, and the image only when nothing else holds it
	_, err = dockerClient.ImageRemove(ctx, ref, client.ImageRemoveOptions{})

	return err
}

// InstallStepBuild is the step of `app:install:step` a rebuild is on while its images build.
const InstallStepBuild = "build"

// buildStepShown is how many characters of a build step the card is given.
const buildStepShown = 120

// "#30 [jarvis-voix 9/18] RUN pip install ...": a step of a build as its plain output
// announces it, with the service (and the stage of a multi-stage Dockerfile) it belongs to.
var buildStepLine = regexp.MustCompile(`^#\d+ \[(.+?) +(\d+)/(\d+)\] (.+)$`)

// buildStep reads a line of a build's plain output; ok is false for anything but a step that begins.
func buildStep(line string) (stage string, n, total int, command string, ok bool) {
	found := buildStepLine.FindStringSubmatch(strings.TrimRight(line, "\r"))
	if found == nil {
		return "", 0, 0, "", false
	}
	n, _ = strconv.Atoi(found[2])
	total, _ = strconv.Atoi(found[3])
	if total <= 0 || n > total {
		return "", 0, 0, "", false
	}

	return found[1], n, total, found[4], true
}

// buildProgress is a build's output read for the dashboard: each step that begins is an
// `app:install-progress` event, twice a second at most. The share is the steps begun over
// the steps announced so far, which grows as services join: a build says no better.
type buildProgress struct {
	say       func(properties map[string]string)
	mu        sync.Mutex
	pending   []byte
	begun     map[string]int
	announced map[string]int
	throttler *Throttler
}

func newBuildProgress(say func(properties map[string]string)) *buildProgress {
	return &buildProgress{say: say, begun: map[string]int{}, announced: map[string]int{}, throttler: NewThrottler(500 * time.Millisecond)}
}

func (w *buildProgress) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.pending = append(w.pending, p...)
	for {
		end := bytes.IndexByte(w.pending, '\n')
		if end < 0 {
			break
		}
		line := string(w.pending[:end])
		w.pending = w.pending[end+1:]

		stage, n, total, command, ok := buildStep(line)
		if !ok {
			continue
		}
		w.begun[stage], w.announced[stage] = n, total

		begun, announced := 0, 0
		for stage := range w.announced {
			begun += w.begun[stage]
			announced += w.announced[stage]
		}
		shown := []rune(fmt.Sprintf("%s %d/%d · %s", stage, n, total, command))
		if len(shown) > buildStepShown {
			shown = append(shown[:buildStepShown], '…')
		}
		w.throttler.ThrottleFunc(func() {
			w.say(map[string]string{
				common.PropertyTypeAppProgress.Name:    strconv.Itoa(begun * 100 / announced),
				common.PropertyTypeAppInstallStep.Name: InstallStepBuild,
				common.PropertyTypeImageName.Name:      string(shown),
			})
		})
	}
	// a line that never ends is not kept for ever
	if len(w.pending) > 64<<10 {
		w.pending = nil
	}

	return len(p), nil
}
