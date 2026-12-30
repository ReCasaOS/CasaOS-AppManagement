package engine

import (
	"context"
	"io"
	"sync"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
)

// Every reads the containers of all the box's engines as one: lists are joined, and a container is
// asked of the engine that has it. It lives as long as the process, while Podman comes and goes.
type Every struct {
	docker, podman *client.Client

	mu       sync.RWMutex
	onPodman map[string]bool // the ids of Podman's last list
}

func NewEvery() (*Every, error) {
	docker, err := Docker.Client()
	if err != nil {
		return nil, err
	}
	podman, err := Podman.client()
	if err != nil {
		docker.Close()
		return nil, err
	}

	return &Every{docker: docker, podman: podman}, nil
}

func (e *Every) Close() error {
	_ = e.podman.Close()
	return e.docker.Close()
}

// ContainerList is Docker's answer, with Podman's containers after it. A Podman that does not
// answer takes nothing from Docker's: the list of the engines says it is down.
func (e *Every) ContainerList(ctx context.Context, o container.ListOptions) ([]container.Summary, error) {
	list, err := e.docker.ContainerList(ctx, o)
	if err != nil || !PodmanHere() || Podman.answers() != nil {
		return list, err
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	more, err := e.podman.ContainerList(ctx, o)
	if err != nil {
		return list, nil
	}
	ids := make(map[string]bool, len(more))
	for _, c := range more {
		ids[c.ID] = true
	}
	e.mu.Lock()
	e.onPodman = ids
	e.mu.Unlock()

	return append(list, more...), nil
}

func (e *Every) ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error) {
	return ask(e, id, func(cli *client.Client) (container.InspectResponse, error) { return cli.ContainerInspect(ctx, id) })
}

func (e *Every) ContainerLogs(ctx context.Context, id string, o container.LogsOptions) (io.ReadCloser, error) {
	return ask(e, id, func(cli *client.Client) (io.ReadCloser, error) { return cli.ContainerLogs(ctx, id, o) })
}

func (e *Every) ContainerStatsOneShot(ctx context.Context, id string) (container.StatsResponseReader, error) {
	return ask(e, id, func(cli *client.Client) (container.StatsResponseReader, error) {
		return cli.ContainerStatsOneShot(ctx, id)
	})
}

// ContainerEvents is what happens to Docker's containers, not to Podman's.
func (e *Every) ContainerEvents(ctx context.Context) (<-chan events.Message, <-chan error) {
	return e.docker.Events(ctx, events.ListOptions{Filters: filters.NewArgs(filters.Arg("type", string(events.ContainerEventType)))})
}

// ask puts the question to Docker, then to Podman when Docker does not know the container; to
// Podman alone for one its last list had.
func ask[T any](e *Every, id string, question func(*client.Client) (T, error)) (T, error) {
	if e.OnPodman(id) {
		if err := Podman.answers(); err != nil {
			var none T
			return none, err
		}

		return question(e.podman)
	}
	answer, err := question(e.docker)
	if cerrdefs.IsNotFound(err) && PodmanHere() && Podman.answers() == nil {
		if other, otherErr := question(e.podman); otherErr == nil {
			return other, nil
		}
	}

	return answer, err
}

// OnPodman says the container was in Podman's last list.
func (e *Every) OnPodman(id string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()

	return e.onPodman[id]
}
