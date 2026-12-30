package dockerstats

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/docker/docker/api/types/container"
	dockerevents "github.com/docker/docker/api/types/events"
)

// Sampling cost: measured on one box only (docs/stats-sampling-cost.md). Strategy A, bounded
// one-shot polling, is the default; per-container streams replace it only if polling
// measures over 0.5 % of one core with 30 containers.

const (
	// maxInFlight bounds the simultaneous stats calls, so a host with hundreds of
	// containers never opens a burst of connections.
	maxInFlight = 8
	// maxStatsBody bounds what is read of one stats answer; a real one is a few KB.
	maxStatsBody = 1 << 20
	// listEvery is how old a kept list gets at most, in case an event was missed.
	listEvery = time.Minute
	// listSettle: a list asked for this soon after an event may not show the change yet.
	listSettle = 2 * time.Second
	// followPause is the wait before a broken event stream is followed again.
	followPause = 5 * time.Second
)

// statsCallTimeout bounds one container's call, so hung containers cannot hold the
// 8 slots until the caller's own deadline. A variable only so tests can shorten it.
var statsCallTimeout = 2 * time.Second

// podmanHere is replaced by tests.
var podmanHere = engine.PodmanHere

// Source is where the sampler reads the containers from.
type Source interface {
	List(ctx context.Context) ([]container.Summary, error)
	Inspect(ctx context.Context, id string) (container.InspectResponse, error)
	// Stats measures the given containers; an id that could not be measured is absent.
	Stats(ctx context.Context, ids []string) map[string]*container.StatsResponse
}

var _ Source = (*DockerSource)(nil)

// dockerAPI is the part of the Docker client the source uses.
type dockerAPI interface {
	ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error)
	ContainerInspect(ctx context.Context, id string) (container.InspectResponse, error)
	ContainerStatsOneShot(ctx context.Context, id string) (container.StatsResponseReader, error)
	ContainerEvents(ctx context.Context) (<-chan dockerevents.Message, <-chan error)
	Close() error
}

// DockerSource reads the containers of every engine through one client shared for the life of the process.
type DockerSource struct {
	api  dockerAPI
	once sync.Once
	err  error

	changedAt atomic.Pointer[time.Time] // the last event; nil while nobody follows them
	list      []container.Summary       // List only
	listedAt  time.Time                 // List only
}

func NewDockerSource() (*DockerSource, error) {
	c, err := engine.NewEvery()
	if err != nil {
		return nil, err
	}
	return &DockerSource{api: c}, nil
}

// Close releases the client; calling it again does nothing.
func (d *DockerSource) Close() error {
	d.once.Do(func() { d.err = d.api.Close() })
	return d.err
}

// List answers from the last list while Follow sees nothing change: with the containerd image store
// a list costs Docker far more than the stats. Podman's events are not followed, so a box with it is
// always asked. Not for concurrent use.
func (d *DockerSource) List(ctx context.Context) ([]container.Summary, error) {
	now, changed, podman := time.Now(), d.changedAt.Load(), podmanHere()
	if !podman && changed != nil && d.listedAt.Sub(*changed) >= listSettle && now.Sub(d.listedAt) < listEvery {
		return d.list, nil
	}
	list, err := d.api.ContainerList(ctx, container.ListOptions{All: true})
	if err == nil && !podman { // Podman's containers must go when it does
		d.list, d.listedAt = list, now
	}
	return list, err
}

// Follow notes when Docker's containers change, until ctx ends.
func (d *DockerSource) Follow(ctx context.Context) {
	for ctx.Err() == nil {
		d.follow(ctx)
		d.changedAt.Store(nil)
		select {
		case <-ctx.Done():
		case <-time.After(followPause):
		}
	}
}

func (d *DockerSource) follow(ctx context.Context) {
	messages, errs := d.api.ContainerEvents(ctx)
	for {
		now := time.Now()
		d.changedAt.Store(&now)
		for exec := true; exec; { // a health check is an exec, and changes nothing by itself
			select {
			case m := <-messages:
				exec = strings.HasPrefix(string(m.Action), "exec_")
			case <-errs: // ctx ending is one too
				return
			}
		}
	}
}

func (d *DockerSource) Inspect(ctx context.Context, id string) (container.InspectResponse, error) {
	return d.api.ContainerInspect(ctx, id)
}

func (d *DockerSource) Stats(ctx context.Context, ids []string) map[string]*container.StatsResponse {
	out := make(map[string]*container.StatsResponse, len(ids))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxInFlight)
loop:
	for _, id := range ids {
		select {
		case sem <- struct{}{}:
			if ctx.Err() != nil { // a free slot and a done context are both ready: select picks at random
				<-sem
				break loop
			}
		case <-ctx.Done():
			break loop
		}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			if s, err := d.one(ctx, id); err == nil {
				mu.Lock()
				out[id] = s
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return out
}

var errStatsTooBig = errors.New("stats answer too large")

func (d *DockerSource) one(ctx context.Context, id string) (*container.StatsResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, statsCallTimeout)
	defer cancel()
	r, err := d.api.ContainerStatsOneShot(ctx, id)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxStatsBody+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxStatsBody {
		return nil, errStatsTooBig
	}
	var s container.StatsResponse
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	return &s, nil
}
