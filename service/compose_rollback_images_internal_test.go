package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
	"gotest.tools/v3/assert"
)

// fakeTagger is a daemon whose tags point at images and whose containers run images,
// and that records the tags it moved and the images it was asked to remove. Any other
// call of the client panics.
type fakeTagger struct {
	client.APIClient
	tags       map[string]string
	containers []container.Summary
	tagged     []client.ImageTagOptions
	digests    map[string][]string // RepoDigests an inspect gives back, by reference
	removed    []client.ImageRemoveOptions
	calls      []string // "tag <target> <source>" and "remove <id>", in order
	// the manifests an inspect gives back, by reference (Docker 28's inspect with manifests)
	manifests map[string][]image.ManifestSummary
	// removing a tag goes as Docker's does: the last name of an image a container uses stays
	dockerRules bool
	tagErr      error // what tagging answers, nothing tagged
}

func (d *fakeTagger) ContainerList(_ context.Context, options client.ContainerListOptions) (client.ContainerListResult, error) {
	project := ""
	for term, values := range options.Filters {
		for value := range values {
			if term == "label" {
				_, project, _ = cutLabel(value)
			}
		}
	}
	items := []container.Summary{}
	for _, c := range d.containers {
		if project == "" || c.Labels[api.ProjectLabel] == project {
			items = append(items, c)
		}
	}

	return client.ContainerListResult{Items: items}, nil
}

func cutLabel(value string) (string, string, bool) {
	for i := range value {
		if value[i] == '=' {
			return value[:i], value[i+1:], true
		}
	}

	return value, "", false
}

func (d *fakeTagger) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	id, ok := d.tags[ref]
	if !ok {
		return client.ImageInspectResult{}, fmt.Errorf("No such image: %s: %w", ref, cerrdefs.ErrNotFound)
	}
	repoTags := []string{}
	for name, of := range d.tags {
		// a `name@digest` too, as containerd's image store does
		if of == id && !strings.HasPrefix(name, "sha256:") {
			repoTags = append(repoTags, name)
		}
	}

	return client.ImageInspectResult{InspectResponse: image.InspectResponse{ID: id, RepoTags: repoTags, RepoDigests: d.digests[ref], Manifests: d.manifests[ref]}}, nil
}

func (d *fakeTagger) ImageTag(_ context.Context, options client.ImageTagOptions) (client.ImageTagResult, error) {
	if d.tagErr != nil {
		return client.ImageTagResult{}, d.tagErr
	}
	d.tagged = append(d.tagged, options)
	d.calls = append(d.calls, "tag "+options.Target+" "+options.Source)
	d.tags[options.Target] = options.Source

	return client.ImageTagResult{}, nil
}

func (d *fakeTagger) ImageRemove(_ context.Context, id string, options client.ImageRemoveOptions) (client.ImageRemoveResult, error) {
	d.removed = append(d.removed, options)
	d.calls = append(d.calls, "remove "+id)
	if d.dockerRules {
		image, tag := d.tags[id]
		if !tag {
			return client.ImageRemoveResult{}, errors.New("No such image: " + id)
		}
		names := 0
		for _, other := range d.tags {
			if other == image {
				names++
			}
		}
		for _, c := range d.containers {
			if names == 1 && c.ImageID == image && !options.Force {
				return client.ImageRemoveResult{}, errors.New("conflict: unable to delete " + id + " (must be forced) - container " + c.ID + " is using its referenced image " + image)
			}
		}
		delete(d.tags, id)
		return client.ImageRemoveResult{}, nil
	}
	delete(d.tags, id) // removing by tag name drops that tag

	return client.ImageRemoveResult{}, errors.New("image is being used by a stopped container") // the outcome is ignored
}

// ImageList answers the "reference" filter, a prefix and a star, from the tags it holds: one
// summary per image, with the tags that match, as Docker lists them.
func (d *fakeTagger) ImageList(_ context.Context, options client.ImageListOptions) (client.ImageListResult, error) {
	prefix := ""
	for pattern := range options.Filters["reference"] {
		prefix = strings.TrimSuffix(pattern, "*")
	}
	byID := map[string]*image.Summary{}
	items := []image.Summary{}
	for tag, id := range d.tags {
		if strings.HasPrefix(tag, prefix) {
			if byID[id] == nil {
				byID[id] = &image.Summary{ID: id}
			}
			byID[id].RepoTags = append(byID[id].RepoTags, tag)
		}
	}
	for _, summary := range byID {
		sort.Strings(summary.RepoTags)
		items = append(items, *summary)
	}

	return client.ImageListResult{Items: items}, nil
}

func (d *fakeTagger) Close() error { return nil }

func aContainer(project, service, imageID string) container.Summary {
	return container.Summary{ImageID: imageID, Labels: map[string]string{api.ProjectLabel: project, api.ServiceLabel: service}}
}

// `nginx:latest` pulled again moves the tag to the new image. A failed update that only
// put the old compose file back started the app on the new image all the same.
func TestAFailedUpdatePointsAMovedTagBackAtTheImageTheAppRan(t *testing.T) {
	daemon := &fakeTagger{
		tags:       map[string]string{"nginx:latest": "sha256:old", "redis:7": "sha256:redis"},
		containers: []container.Summary{aContainer("web", "web", "sha256:old"), aContainer("web", "cache", "sha256:redis")},
	}
	app := &ComposeApp{Name: "web", Services: types.Services{
		"web":    {Name: "web", Image: "nginx:latest"},
		"cache":  {Name: "cache", Image: "redis:7"},
		"pinned": {Name: "pinned", Image: "postgres@sha256:aaaa"},
		"gone":   {Name: "gone", Image: "nothing:here"},
		"built":  {Name: "built"},
	}}

	held := imagesRunBy(context.Background(), daemon, app)
	// a digest does not move, and an image the daemon does not hold has nothing to go back to
	assert.DeepEqual(t, held, map[string]string{"nginx:latest": "sha256:old", "redis:7": "sha256:redis"})

	// the update pulled a newer nginx under the same tag, and redis did not move
	daemon.tags["nginx:latest"] = "sha256:new"
	pointTagsBack(context.Background(), daemon, "web", held)

	assert.DeepEqual(t, daemon.tagged, []client.ImageTagOptions{{Source: "sha256:old", Target: "nginx:latest"}})
}

// Two apps on `redis:7`: B was updated last week, so the tag points at the new image, but
// A still runs the old one. What A goes back to is what its container ran, not the tag.
func TestWhatIsNotedIsTheImageTheContainersRunNotTheTag(t *testing.T) {
	daemon := &fakeTagger{
		tags:       map[string]string{"redis:7": "sha256:y"},
		containers: []container.Summary{aContainer("a", "cache", "sha256:x"), aContainer("b", "cache", "sha256:y")},
	}
	app := &ComposeApp{Name: "a", Services: types.Services{"cache": {Name: "cache", Image: "redis:7"}}}

	assert.DeepEqual(t, imagesRunBy(context.Background(), daemon, app), map[string]string{"redis:7": "sha256:x"})
}

// Pointing a tag back that another app runs would take that app back a version at its
// next start: the tag is left where it is.
func TestATagAnotherAppRunsIsLeftWhereItIs(t *testing.T) {
	daemon := &fakeTagger{
		tags:       map[string]string{"redis:7": "sha256:y"},
		containers: []container.Summary{aContainer("a", "cache", "sha256:y"), aContainer("b", "cache", "sha256:y")},
	}

	pointTagsBack(context.Background(), daemon, "a", map[string]string{"redis:7": "sha256:x"})

	assert.Equal(t, len(daemon.tagged), 0)
	assert.Equal(t, daemon.tags["redis:7"], "sha256:y")
}
func TestHeldImagesGetTheirTag(t *testing.T) {
	daemon := &fakeTagger{tags: map[string]string{}}

	err := holdBeforeUpdateImages(context.Background(), daemon, "web", map[string]string{"app": "sha256:aaa", "DB/1": "sha256:bbb"}, "20261201T100000.000Z")

	assert.NilError(t, err)
	assert.DeepEqual(t, daemon.tags, map[string]string{
		"recasaos-before-update/web:app-20261201T100000.000Z":  "sha256:aaa",
		"recasaos-before-update/web:DB-1-20261201T100000.000Z": "sha256:bbb",
	})
}

func TestAnAppNameThatIsNotARepositoryIsSanitized(t *testing.T) {
	daemon := &fakeTagger{tags: map[string]string{}}

	assert.NilError(t, holdBeforeUpdateImages(context.Background(), daemon, "My App", map[string]string{"-.svc": "sha256:aaa"}, "s1"))

	assert.DeepEqual(t, daemon.tags, map[string]string{"recasaos-before-update/my-app:_-.svc-s1": "sha256:aaa"})
}

func TestReleaseRemovesOnlyThisAppsTags(t *testing.T) {
	daemon := &fakeTagger{tags: map[string]string{
		"recasaos-before-update/web:app-s1":   "sha256:aaa",
		"recasaos-before-update/web:db-s1":    "sha256:bbb",
		"recasaos-before-update/web-x:app-s1": "sha256:ccc",
		"nginx:latest":                        "sha256:aaa",
	}}

	_ = releaseBeforeUpdateImages(context.Background(), daemon, "web", "s1")

	assert.DeepEqual(t, daemon.tags, map[string]string{
		"recasaos-before-update/web-x:app-s1": "sha256:ccc",
		"nginx:latest":                        "sha256:aaa",
	})
	for _, o := range daemon.removed {
		assert.Assert(t, !o.Force)
	}
}

func TestReleaseKeepsTheOtherStampsTags(t *testing.T) {
	daemon := &fakeTagger{tags: map[string]string{
		"recasaos-before-update/web:app-s1": "sha256:aaa",
		"recasaos-before-update/web:app-s2": "sha256:bbb",
	}}

	_ = releaseBeforeUpdateImages(context.Background(), daemon, "web", "s1")

	assert.DeepEqual(t, daemon.tags, map[string]string{"recasaos-before-update/web:app-s2": "sha256:bbb"})
}
