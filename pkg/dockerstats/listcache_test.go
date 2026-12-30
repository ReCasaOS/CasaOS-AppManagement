package dockerstats

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"gotest.tools/v3/assert"
)

func init() { podmanHere = func() bool { return false } } // whatever the machine that runs the tests has

// followed starts Follow on a fake and returns once its stream is open.
func followed(t *testing.T) (*DockerSource, *fakeAPI) {
	t.Helper()
	pause := followPause
	followPause = time.Millisecond
	f := &fakeAPI{streams: make(chan *fakeStream, 1)}
	s := &DockerSource{api: f}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Follow(ctx) }()
	t.Cleanup(func() { cancel(); <-done; followPause = pause })
	return s, f
}

func (s *DockerSource) following() bool {
	s.cache.mu.Lock()
	defer s.cache.mu.Unlock()
	return s.cache.following
}

// settle makes the last change old enough for a list to be kept.
func (s *DockerSource) settle() {
	s.cache.mu.Lock()
	defer s.cache.mu.Unlock()
	s.cache.changedAt = s.cache.changedAt.Add(-listSettle)
}

func (s *DockerSource) kept() bool {
	_, ok := s.cache.get(time.Now())
	return ok
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 2000 {
		if ok() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("never happened: %s", what)
}

func list(t *testing.T, s *DockerSource) []container.Summary {
	t.Helper()
	l, err := s.List(context.Background())
	assert.NilError(t, err)
	return l
}

// keeping is a followed source that has a list and keeps it.
func keeping(t *testing.T) (*DockerSource, *fakeAPI, *fakeStream) {
	t.Helper()
	s, f := followed(t)
	stream := <-f.streams
	waitFor(t, "the stream is open", s.following)
	s.settle()
	list(t, s)
	assert.Assert(t, s.kept())
	return s, f, stream
}

func TestWithoutFollowEveryListAsksDocker(t *testing.T) {
	f := &fakeAPI{}
	s := &DockerSource{api: f}
	for range 3 {
		list(t, s)
	}
	assert.Equal(t, f.lists.Load(), int32(3))
}

func TestAQuietBoxIsListedOnce(t *testing.T) {
	s, f, _ := keeping(t)
	for range 5 {
		assert.Equal(t, list(t, s)[0].ID, "a")
	}
	assert.Equal(t, f.lists.Load(), int32(1))
}

func TestTheCallerMayChangeTheListItGets(t *testing.T) {
	s, _, _ := keeping(t)
	list(t, s)[0].ID = "changed"
	assert.Equal(t, list(t, s)[0].ID, "a")
}

func TestAChangeIsListedAgain(t *testing.T) {
	for _, a := range []events.Action{
		events.ActionCreate, events.ActionStart, events.ActionDie, events.ActionDestroy, events.ActionRename,
		events.ActionPause, events.ActionUnPause, "health_status: unhealthy", "an action of tomorrow",
	} {
		t.Run(string(a), func(t *testing.T) {
			s, f, stream := keeping(t)
			stream.messages <- events.Message{Action: a}
			waitFor(t, "the list is dropped", func() bool { return !s.kept() })
			list(t, s)
			assert.Equal(t, f.lists.Load(), int32(2))
		})
	}
}

func TestAHealthCheckRunningIsNotAChange(t *testing.T) {
	s, f, stream := keeping(t)
	for _, a := range []events.Action{"exec_create: /bin/sh -c curl", "exec_start: /bin/sh -c curl", "exec_die", "top", "attach", "resize"} {
		stream.messages <- events.Message{Action: a}
	}
	stream.messages <- events.Message{Action: "top"} // received: the ones before it were handled
	list(t, s)
	assert.Equal(t, f.lists.Load(), int32(1))
}

func TestABrokenStreamListsEveryTimeUntilFollowedAgain(t *testing.T) {
	s, f, stream := keeping(t)
	stream.errs <- errors.New("Docker restarts")
	again := <-f.streams // followed again
	assert.Assert(t, again != stream)
	assert.Assert(t, !s.kept(), "a list from before the break must not be used")
	waitFor(t, "the stream is open", s.following)
	s.settle()
	list(t, s)
	assert.Assert(t, s.kept())
	assert.Equal(t, f.lists.Load(), int32(2))
}

func TestFollowEndsWithItsContextAndKeepsNothing(t *testing.T) {
	f := &fakeAPI{streams: make(chan *fakeStream, 1)}
	s := &DockerSource{api: f}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Follow(ctx) }()
	<-f.streams
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Follow did not end")
	}
	assert.Assert(t, !s.following())
}

func TestTheStreamAsksForContainersSinceBeforeItOpened(t *testing.T) {
	_, f := followed(t)
	o := (<-f.streams).options
	assert.Assert(t, o.Since != "")
	assert.DeepEqual(t, o.Filters.Get("type"), []string{"container"})
	assert.Equal(t, len(o.Filters.Get("event")), 0) // an unknown action must be received
}

func TestAFailedListIsNotKept(t *testing.T) {
	s, f, stream := keeping(t)
	stream.messages <- events.Message{Action: events.ActionDie}
	waitFor(t, "the list is dropped", func() bool { return !s.kept() })
	s.settle()
	f.listErr = errors.New("Docker is away")
	_, err := s.List(context.Background())
	assert.ErrorContains(t, err, "away")
	assert.Assert(t, !s.kept())
}

func TestWithPodmanEveryListAsksTheEngines(t *testing.T) {
	s, f, _ := keeping(t)
	podmanHere = func() bool { return true }
	defer func() { podmanHere = func() bool { return false } }()
	list(t, s)
	list(t, s)
	assert.Equal(t, f.lists.Load(), int32(3))
}

func TestWhenAListIsKept(t *testing.T) {
	at := time.Now()
	one := []container.Summary{{ID: "a"}}
	for name, tc := range map[string]struct {
		asked, read time.Duration // since the last change
		following   bool
		want        bool
	}{
		"settled":                         {listSettle, listSettle + time.Second, true, true},
		"asked for too soon after it":     {listSettle - 1, listSettle, true, false},
		"asked for before it":             {-time.Second, time.Second, true, false},
		"almost a minute old":             {listSettle, listSettle + listEvery - 1, true, true},
		"a minute old":                    {listSettle, listSettle + listEvery, true, false},
		"nobody listens for what changes": {listSettle, listSettle + 1, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			var c listCache
			c.changed(at, tc.following)
			c.put(one, at.Add(tc.asked))
			_, ok := c.get(at.Add(tc.read))
			assert.Equal(t, ok, tc.want)
		})
	}
}

func TestAnEmptyListIsKeptToo(t *testing.T) {
	var c listCache
	at := time.Now()
	c.changed(at.Add(-listSettle), true)
	c.put(nil, at)
	l, ok := c.get(at)
	assert.Assert(t, ok)
	assert.Equal(t, len(l), 0)
}
