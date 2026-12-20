package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
	"go.uber.org/zap"
)

// Podman has no daemon to start the containers again when the box starts. Before 6.2 its own
// service only brings back those of the policy `always`, and most compose files say
// `unless-stopped`: after each boot, this starts what Docker would have started.

var (
	// PodmanStoppedPath lists the ids of Podman's containers a person stopped.
	PodmanStoppedPath = "/var/lib/casaos/podman-stopped.json"
	podmanStopped     = &appList{path: &PodmanStoppedPath, what: "the list of the containers stopped on Podman cannot be read, so none is taken for stopped"}

	podmanBootPath = "/var/lib/casaos/podman-boot-id"
	bootIDPath     = "/proc/sys/kernel/random/boot_id"

	podmanBootEvery = 10 * time.Second
)

// podmanBootWindow is how long the containers that do not start are tried again: a storage that
// is mounted late, a network that is not there yet.
const podmanBootWindow = 15 * time.Minute

// podmanContainers is what the pass needs of Podman.
type podmanContainers interface {
	ContainerList(ctx context.Context, o container.ListOptions) ([]container.Summary, error)
	ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error)
	ContainerStart(ctx context.Context, id string, o container.StartOptions) error
}

// StartPodmanAppsAfterBoot runs once after each boot, and returns when everything that had to
// start did, or past podmanBootWindow.
func StartPodmanAppsAfterBoot(ctx context.Context) {
	startPodmanAppsAfterBoot(ctx, func() (podmanContainers, func(), error) {
		if !engine.PodmanHere() {
			return nil, nil, ErrPodmanMissing
		}
		cli, err := engine.Podman.Client(client.WithTimeout(time.Minute))
		if err != nil {
			return nil, nil, err
		}

		return cli, func() { cli.Close() }, nil
	})
}

func startPodmanAppsAfterBoot(ctx context.Context, open func() (podmanContainers, func(), error)) {
	now, err := os.ReadFile(bootIDPath)
	if err != nil {
		logger.Error("this boot cannot be told from the last one: Podman's apps are not started", zap.Error(err))
		return
	}
	last, err := os.ReadFile(podmanBootPath)
	if err == nil && string(last) == string(now) {
		return
	}
	if err != nil {
		// the first time, nothing says why a container is stopped: it stays so until somebody starts it
		if err := rememberAllStopped(ctx, open); err != nil && !errors.Is(err, ErrPodmanMissing) {
			logger.Error("Podman's stopped containers cannot be listed", zap.Error(err))
			return // the next start of the service takes it up again
		}
	} else {
		for started := time.Now(); ; {
			done, err := startPodmanContainers(ctx, open)
			if done {
				break
			}
			if time.Since(started) > podmanBootWindow {
				logger.Error("some of Podman's apps did not start after the boot", zap.Error(err))
				break
			}
			select {
			case <-ctx.Done():
				return // the next start of the service takes it up again
			case <-time.After(podmanBootEvery):
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(podmanBootPath), 0o755); err != nil {
		logger.Error("the boot cannot be written down", zap.Error(err))
		return
	}
	if err := os.WriteFile(podmanBootPath, now, 0o644); err != nil {
		logger.Error("the boot cannot be written down", zap.Error(err))
	}
}

func rememberAllStopped(ctx context.Context, open func() (podmanContainers, func(), error)) error {
	cli, closeIt, err := open()
	if err != nil {
		return err
	}
	defer closeIt()
	list, err := exitedOfApps(ctx, cli)
	if err != nil {
		return err
	}
	for _, c := range list {
		if err := podmanStopped.Set(c.ID, true); err != nil {
			return err
		}
	}

	return nil
}

func exitedOfApps(ctx context.Context, cli podmanContainers) ([]container.Summary, error) {
	return cli.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(
		filters.Arg("label", api.ProjectLabel), filters.Arg("status", string(container.StateExited)),
	)})
}

// startPodmanContainers is one pass. It is done when nothing is left to try again.
func startPodmanContainers(ctx context.Context, open func() (podmanContainers, func(), error)) (bool, error) {
	cli, closeIt, err := open()
	if err != nil {
		return len(PodmanApps.List()) == 0, err // no Podman, and no app on it: nothing to wait for
	}
	defer closeIt()

	// one-off containers are left out below: somebody's `compose run`, not the app
	list, err := exitedOfApps(ctx, cli)
	if err != nil {
		return false, err
	}

	done := true
	var last error
	for _, c := range list {
		if c.Labels[api.OneoffLabel] == "True" {
			continue
		}
		inspected, err := cli.ContainerInspect(ctx, c.ID)
		if err != nil || inspected.HostConfig == nil {
			done, last = done && err == nil, err
			continue
		}
		if !startsAfterBoot(inspected.HostConfig.RestartPolicy.Name, podmanStopped.Has(c.ID)) {
			continue
		}
		app := c.Labels[api.ProjectLabel]
		// held, or a restore could begin and copy under a container that starts
		end, err := Begin(app, "boot start")
		if err != nil {
			done, last = false, err
			continue
		}
		err = cli.ContainerStart(ctx, c.ID, container.StartOptions{})
		end()
		if err != nil {
			logger.Error("a container of Podman did not start after the boot", zap.Error(err), zap.String("app", app), zap.String("container", strings.Join(c.Names, " ")))
			done, last = false, err
		}
	}

	return done, last
}

// startsAfterBoot is what Docker does with each policy when it starts.
func startsAfterBoot(policy container.RestartPolicyMode, stopped bool) bool {
	return policy == container.RestartPolicyAlways || policy == container.RestartPolicyUnlessStopped && !stopped
}
