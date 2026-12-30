package dockerstats

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
)

const (
	// listEvery is how old a kept list gets at most, for an event that was never seen.
	listEvery = time.Minute
	// listSettle: Docker may announce a change just before its lists show it, so a list
	// asked for this soon after an event is used but not kept.
	listSettle = 2 * time.Second
)

// followPause is the wait before a broken event stream is followed again. A variable only so
// tests can shorten it.
var followPause = 5 * time.Second

// podmanHere is replaced by tests.
var podmanHere = engine.PodmanHere

// listCache keeps Docker's last list of the containers while nothing happens to them. With the
// containerd image store Docker reads every container's image again for each list, which costs far
// more than the stats themselves. The zero value keeps nothing.
type listCache struct {
	mu        sync.Mutex
	following bool // the event stream is open
	changedAt time.Time
	list      []container.Summary
	listedAt  time.Time // when the kept list was asked for; zero: none
}

// get returns the kept list if it still holds at now.
func (c *listCache) get(now time.Time) ([]container.Summary, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.following || c.listedAt.IsZero() || now.Sub(c.listedAt) >= listEvery {
		return nil, false
	}
	return slices.Clone(c.list), true
}

// put keeps a list asked for at askedAt, unless something changed since or just before.
func (c *listCache) put(list []container.Summary, askedAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.following || askedAt.Before(c.changedAt.Add(listSettle)) {
		return
	}
	c.list, c.listedAt = slices.Clone(list), askedAt
}

// changed drops the kept list; following says whether later changes will be heard of.
func (c *listCache) changed(now time.Time, following bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.following, c.changedAt = following, now
	c.list, c.listedAt = nil, time.Time{}
}

// Follow listens to Docker's events until ctx ends, so that List can answer from the last list
// while nothing changes. Without it, or while the stream is broken, List asks Docker every time.
func (d *DockerSource) Follow(ctx context.Context) {
	for ctx.Err() == nil {
		d.follow(ctx)
		select {
		case <-ctx.Done():
		case <-time.After(followPause):
		}
	}
}

// follow reads one stream of events until it breaks.
func (d *DockerSource) follow(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx) // ends the client's reader with the stream
	defer cancel()
	defer func() { d.cache.changed(time.Now(), false) }()

	messages, errs := d.api.ContainerEvents(ctx, events.ListOptions{
		// Docker answers just before it subscribes: ask for what happened in between too
		Since: strconv.FormatInt(time.Now().Unix(), 10),
		// not filtered by action: one this code does not know must count as a change
		Filters: filters.NewArgs(filters.Arg("type", string(events.ContainerEventType))),
	})
	d.cache.changed(time.Now(), true)
	for {
		select {
		case <-ctx.Done():
			return
		case <-errs:
			return
		case m := <-messages:
			if changesList(m.Action) {
				d.cache.changed(time.Now(), true)
			}
		}
	}
}

// changesList is false for the actions that leave a container's line in the list as it was. The
// exec ones matter: a health check is an exec, every few seconds for some containers.
func changesList(a events.Action) bool {
	if strings.HasPrefix(string(a), "exec_") { // "exec_start: /bin/sh -c ..."
		return false
	}
	switch a {
	case events.ActionTop, events.ActionAttach, events.ActionDetach, events.ActionResize,
		events.ActionCopy, events.ActionArchivePath, events.ActionExtractToDir, events.ActionExport:
		return false
	}
	return true
}
