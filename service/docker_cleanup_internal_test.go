package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/compose/v5/pkg/api"
	dockertypes "github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"gotest.tools/v3/assert"
)

func emptyProtection() cleanupProtection {
	return cleanupProtection{
		Projects: map[string]struct{}{}, Images: map[string]struct{}{},
		Repos: map[string]struct{}{}, Volumes: map[string]struct{}{},
	}
}

func protectionOf(t *testing.T, projects ...*types.Project) cleanupProtection {
	t.Helper()
	protection := emptyProtection()
	for _, project := range projects {
		assert.NilError(t, protection.protect(project))
	}

	return protection
}

const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// an app with one image by tag, one by digest, one it builds, and two volumes
func jellyfin() *types.Project {
	return &types.Project{
		Name: "jellyfin",
		Services: types.Services{
			"web":   {Name: "web", Image: "linuxserver/jellyfin:10.9"},
			"db":    {Name: "db", Image: "postgres@sha256:" + sha},
			"proxy": {Name: "proxy", Build: &types.BuildConfig{Context: "."}},
		},
		Volumes: types.Volumes{"data": {Name: "jellyfin_data"}, "shared": {Name: "media", External: true}},
	}
}

func ids(images []codegen.CleanupImage) []string {
	out := []string{}
	for _, img := range images {
		out = append(out, img.Id)
	}

	return out
}

// Docker calls an image unused when no container holds it. Here an app without a
// container still owns its images: only what no installed app names is a leftover.
func TestLeftoverImagesAreWhatNoContainerHoldsAndNoAppNames(t *testing.T) {
	protection := protectionOf(t, jellyfin())

	for name, c := range map[string]struct {
		img  image.Summary
		left bool
	}{
		"an old tag of the image of an installed app": {image.Summary{RepoTags: []string{"linuxserver/jellyfin:10.8"}}, true},
		"an image of no app":                          {image.Summary{RepoTags: []string{"alpine:3.20"}}, true},
		"the tag an app names":                        {image.Summary{RepoTags: []string{"linuxserver/jellyfin:10.9"}}, false},
		"the same, spelled in full":                   {image.Summary{RepoTags: []string{"docker.io/linuxserver/jellyfin:10.9"}}, false},
		"one of two tags belongs to an app":           {image.Summary{RepoTags: []string{"alpine:3.20", "linuxserver/jellyfin:10.9"}}, false},
		"the digest an app pins":                      {image.Summary{RepoTags: []string{"postgres:16"}, RepoDigests: []string{"postgres@sha256:" + sha}}, false},
		"what compose built for a service":            {image.Summary{RepoTags: []string{"jellyfin-proxy:latest"}}, false},
		"a deployment from a repository":              {image.Summary{RepoTags: []string{"myapp-web:git-0123456789ab"}}, false},
		// the image an app ran before its update, held for going back
		"held by a copy before an update": {image.Summary{RepoTags: []string{"recasaos-before-update/web:app-20261201T100000.000Z"}}, false},
		"a container holds it":                        {image.Summary{RepoTags: []string{"alpine:3.20"}, Containers: 1}, false},
		// -1 is "not counted", which is not zero
		"a count the daemon did not give": {image.Summary{RepoTags: []string{"alpine:3.20"}, Containers: -1}, false},
		// counted apart, as an old app version
		"a dangling image":           {image.Summary{RepoTags: []string{"<none>:<none>"}}, false},
		"no tag at all":              {image.Summary{RepoDigests: []string{"alpine@sha256:" + sha}}, false},
		"a name that cannot be read": {image.Summary{RepoTags: []string{"Not A Reference"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			c.img.ID = "sha256:one"
			got := leftoverImages([]*image.Summary{&c.img, nil}, protection, containerHolds{}, nil)
			assert.Equal(t, len(got) == 1, c.left, "%v", got)
		})
	}
}

func TestLeftoverImagesCountWhatTheyDoNotShareBiggestFirst(t *testing.T) {
	got := leftoverImages([]*image.Summary{
		{ID: "small", RepoTags: []string{"b:1", "a:1"}, Size: 900, SharedSize: 850},
		{ID: "big", RepoTags: []string{"c:1"}, Size: 300, SharedSize: -1},
	}, emptyProtection(), containerHolds{}, nil)

	assert.DeepEqual(t, ids(got), []string{"big", "small"})
	assert.Equal(t, got[0].Size, int64(300))
	assert.Equal(t, got[1].Size, int64(50))
	assert.DeepEqual(t, got[1].Tags, []string{"a:1", "b:1"})
}

func aVolume(name string, refs int64, labels map[string]string) *volume.Volume {
	return &volume.Volume{Name: name, Labels: labels, CreatedAt: "2026-11-01T10:00:00Z", UsageData: &volume.UsageData{Size: 100, RefCount: refs}}
}

func TestLeftoverVolumesAreWhatNoContainerHoldsAndNoAppOwns(t *testing.T) {
	protection := protectionOf(t, jellyfin())
	of := func(project string) map[string]string {
		return map[string]string{"com.docker.compose.project": project}
	}

	for name, c := range map[string]struct {
		volume *volume.Volume
		left   bool
	}{
		"of an app that was removed":        {aVolume("immich_pgdata", 0, of("immich")), true},
		"made by hand":                      {aVolume("scratch", 0, nil), true},
		"of an installed app, by its label": {aVolume("whatever", 0, of("jellyfin")), false},
		"declared by an installed app":      {aVolume("jellyfin_data", 0, nil), false},
		"an external one an app declares":   {aVolume("media", 0, nil), false},
		"a container holds it":              {aVolume("scratch", 1, nil), false},
		"a count the daemon did not give":   {aVolume("scratch", -1, nil), false},
		"no usage data at all":              {&volume.Volume{Name: "scratch"}, false},
		"of a stack of the cluster":         {aVolume("blog_db", 0, map[string]string{"com.docker.stack.namespace": "blog"}), false},
		"nothing":                           {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			got := leftoverVolumes(dockertypes.DiskUsage{Volumes: []*volume.Volume{c.volume}}, protection, containerHolds{})
			assert.Equal(t, len(got) == 1, c.left, "%v", got)
		})
	}

	// the app that made it is said, so the owner knows whose data this was
	got := leftoverVolumes(dockertypes.DiskUsage{Volumes: []*volume.Volume{aVolume("immich_pgdata", 0, of("immich"))}}, protection, containerHolds{})
	assert.Equal(t, *got[0].App, "immich")
	assert.Equal(t, got[0].Created.Year(), 2026)
}

// `ghcr.io/x/chatbot-ui@undefined` held the whole cleanup on a real box. Docker cannot
// read such a reference, so no image was ever pulled under it and it names none the
// daemon holds: it is no reason to offer nothing. Its repository can be read, and every
// image of it is kept.
func TestAnImageReferenceThatCannotBeReadKeepsItsRepositoryAndHoldsNothing(t *testing.T) {
	protection := emptyProtection()
	assert.NilError(t, protection.protect(&types.Project{Name: "chatbot-ui", Services: types.Services{
		"web":  {Name: "web", Image: "ghcr.io/mckaywrigley/chatbot-ui@undefined"},
		"side": {Name: "side", Image: "registry.local:5000/team/side:bad tag"},
		"odd":  {Name: "odd", Image: "Not A Reference"},
	}}))

	left := leftoverImages([]*image.Summary{
		{ID: "kept", RepoTags: []string{"ghcr.io/mckaywrigley/chatbot-ui:main"}},
		{ID: "kept-too", RepoTags: []string{"registry.local:5000/team/side:1"}},
		{ID: "left", RepoTags: []string{"alpine:3.20"}},
	}, protection, containerHolds{}, nil)
	assert.DeepEqual(t, ids(left), []string{"left"})

	// and its volumes are the app's all the same
	_, owned := protection.Projects["chatbot-ui"]
	assert.Assert(t, owned)
}

func TestRepositoryOfReadsWhatItCan(t *testing.T) {
	for ref, want := range map[string]string{
		"ghcr.io/mckaywrigley/chatbot-ui@undefined": "ghcr.io/mckaywrigley/chatbot-ui",
		"nginx:bad tag":                           "docker.io/library/nginx",
		"registry.local:5000/team/side:bad tag":   "registry.local:5000/team/side",
		"registry.local:5000/team/side@sha256:zz": "registry.local:5000/team/side",
		"Not A Reference":                         "",
		"":                                        "",
	} {
		assert.Equal(t, repositoryOf(ref), want, ref)
	}
}

// A prune deletes the shared records too (CasaOS#314: a cache all shared with an image
// was shown as nearly nothing), and says how much of it images share.
func TestBuildCacheSizeCountsWhatNoBuildUses(t *testing.T) {
	total, shared := buildCacheSize([]*build.CacheRecord{
		{Size: 100}, {Size: 50, InUse: true}, {Size: 30, Shared: true}, {Size: 7, Shared: true, InUse: true}, nil,
	})
	assert.Equal(t, total, int64(130))
	assert.Equal(t, shared, int64(30))
}

func TestTheReportSaysHowMuchOfTheBuildCacheImagesShare(t *testing.T) {
	daemon := aBox(t)
	daemon.usage.BuildCache = []*build.CacheRecord{{Size: 4096, Shared: true}, {Size: 24}}

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)

	assert.Equal(t, report.BuildCache, int64(4120))
	assert.Assert(t, report.BuildCacheShared != nil)
	assert.Equal(t, *report.BuildCacheShared, int64(4096))

	// nothing shared is said as 0, not left out: left out is a box older than the field
	daemon.usage.BuildCache = []*build.CacheRecord{{Size: 24}}
	report, err = dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)

	assert.Equal(t, report.BuildCache, int64(24))
	assert.Assert(t, report.BuildCacheShared != nil)
	assert.Equal(t, *report.BuildCacheShared, int64(0))
}

// fakeCleanupDaemon answers a disk usage and records what it was asked to delete: what
// reaches the daemon is the proof, not the list the screen showed.
type fakeCleanupDaemon struct {
	usage dockertypes.DiskUsage
	// what DiskUsage was asked to measure
	kinds []dockertypes.DiskUsageObject
	// the dangling images, and the filter ImageList was handed
	dangling []image.Summary
	listed   filters.Args
	// whether ImageList was asked to count each image's containers
	counted bool
	// names that are removed without the image going: another name still points at it
	lingers map[string]bool
	images  []string
	forced  bool
	volumes []string
	pruned  *build.CachePruneOptions
	refuse  map[string]error
	// the containers there are, those there are from the second reading on when later is
	// set, and whether stopped ones were asked for
	containers []container.Summary
	later      []container.Summary
	listErr    error
	reads      int
	allListed  bool
	// what VolumeList answers: the measured volumes, or this error
	volumeListErr error
	// what the containers answer from the reading laterErrFrom on (the second when 0), when
	// they cannot be read then
	laterErr     error
	laterErrFrom int
	// the image ids ImageInspect finds by name; any other name is no image, unless
	// inspectErr says the daemon cannot be asked
	refs       map[string]string
	inspectErr error
}

func (d *fakeCleanupDaemon) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (image.InspectResponse, error) {
	if d.inspectErr != nil {
		return image.InspectResponse{}, d.inspectErr
	}
	if id, ok := d.refs[ref]; ok {
		return image.InspectResponse{ID: id}, nil
	}
	// an image asked for by its id or by one of its names is one of the daemon's
	for _, img := range d.usage.Images {
		if img != nil && (img.ID == ref || slices.Contains(img.RepoTags, ref)) {
			return image.InspectResponse{ID: img.ID, RepoTags: img.RepoTags}, nil
		}
	}

	return image.InspectResponse{}, fmt.Errorf("no such image: %s: %w", ref, cerrdefs.ErrNotFound)
}

func (d *fakeCleanupDaemon) VolumeList(_ context.Context, _ volume.ListOptions) (volume.ListResponse, error) {
	if d.volumeListErr != nil {
		return volume.ListResponse{}, d.volumeListErr
	}

	return volume.ListResponse{Volumes: d.usage.Volumes}, nil
}

func (d *fakeCleanupDaemon) ContainerList(_ context.Context, options container.ListOptions) ([]container.Summary, error) {
	d.reads++
	d.allListed = options.All
	if d.listErr != nil {
		return nil, d.listErr
	}
	if d.laterErr != nil && d.reads >= max(d.laterErrFrom, 2) {
		return nil, d.laterErr
	}
	if d.later != nil && d.reads > 1 {
		return d.later, nil
	}

	return d.containers, nil
}

// stoppedContainer is a stopped container of no app, as the list of containers gives it.
func stoppedContainer(imageID string, mounts ...container.MountPoint) container.Summary {
	return container.Summary{ID: "c-" + imageID, ImageID: imageID, State: container.StateExited, Mounts: mounts}
}

func aBind(source string) container.MountPoint {
	return container.MountPoint{Type: mount.TypeBind, Source: source, Destination: "/data"}
}

func (d *fakeCleanupDaemon) DiskUsage(_ context.Context, options dockertypes.DiskUsageOptions) (dockertypes.DiskUsage, error) {
	d.kinds = options.Types

	return d.usage, nil
}

func (d *fakeCleanupDaemon) ImageList(_ context.Context, options image.ListOptions) ([]image.Summary, error) {
	d.listed = options.Filters
	d.counted = options.ContainerCount

	return d.dangling, nil
}

func (d *fakeCleanupDaemon) ImageRemove(_ context.Context, ref string, options image.RemoveOptions) ([]image.DeleteResponse, error) {
	d.forced = d.forced || options.Force
	if err := d.refuse[ref]; err != nil {
		return nil, err
	}
	d.images = append(d.images, ref)
	if d.lingers[ref] {
		return []image.DeleteResponse{{Untagged: ref}}, nil
	}

	return []image.DeleteResponse{{Untagged: ref}, {Deleted: "sha256:gone"}}, nil
}

func (d *fakeCleanupDaemon) VolumeRemove(_ context.Context, name string, force bool) error {
	d.forced = d.forced || force
	if err := d.refuse[name]; err != nil {
		return err
	}
	d.volumes = append(d.volumes, name)

	return nil
}

func (d *fakeCleanupDaemon) BuildCachePrune(_ context.Context, opts build.CachePruneOptions) (*build.CachePruneReport, error) {
	d.pruned = &opts

	return &build.CachePruneReport{SpaceReclaimed: 42}, nil
}

// aBox is a daemon with the image and the volume of an app, and a leftover of each.
func aBox(t *testing.T) *fakeCleanupDaemon {
	t.Helper()
	was := appsProtection
	protection := protectionOf(t, jellyfin())
	appsProtection = func(context.Context) (cleanupProtection, error) { return protection, nil }
	t.Cleanup(func() { appsProtection = was })

	return &fakeCleanupDaemon{usage: dockertypes.DiskUsage{
		Images: []*image.Summary{
			{ID: "app", RepoTags: []string{"linuxserver/jellyfin:10.9"}, Size: 500},
			{ID: "old", RepoTags: []string{"linuxserver/jellyfin:10.8", "jf:old"}, Size: 400},
		},
		Volumes: []*volume.Volume{aVolume("jellyfin_data", 0, nil), aVolume("scratch", 0, nil)},
	}}
}

func TestTheReportListsLeftoversOnly(t *testing.T) {
	report, err := dockerCleanup(context.Background(), aBox(t))
	assert.NilError(t, err)

	assert.Equal(t, report.Held, "")
	assert.DeepEqual(t, ids(report.Images), []string{"old"})
	assert.Equal(t, len(report.Volumes), 1)
	assert.Equal(t, report.Volumes[0].Name, "scratch")
}

// The body of a deletion can only narrow the list: the image or the volume of an app,
// asked for by its name, is refused and never reaches the daemon.
func TestADeletionNeverReachesWhatAnAppOwns(t *testing.T) {
	daemon := aBox(t)

	images, err := removeLeftoverImages(context.Background(), daemon, []string{"old", "app", "unknown"})
	assert.NilError(t, err)
	assert.DeepEqual(t, images.Removed, []string{"old"})
	assert.Equal(t, images.Size, int64(400))
	assert.Equal(t, len(images.Refused), 2)
	// by each of its names: by id an image with two names is refused unless forced
	assert.DeepEqual(t, daemon.images, []string{"jf:old", "linuxserver/jellyfin:10.8"})

	volumes, err := removeLeftoverVolumes(context.Background(), daemon, []string{"scratch", "jellyfin_data"})
	assert.NilError(t, err)
	assert.DeepEqual(t, volumes.Removed, []string{"scratch"})
	assert.Equal(t, volumes.Refused["jellyfin_data"], "not a leftover any more")
	assert.DeepEqual(t, daemon.volumes, []string{"scratch"})

	assert.Assert(t, !daemon.forced, "nothing is ever forced")
}

func TestWhatTheDaemonRefusesIsSaidAndNotCounted(t *testing.T) {
	daemon := aBox(t)
	daemon.refuse = map[string]error{"scratch": errors.New("volume is in use"), "jf:old": errors.New("conflict")}

	volumes, err := removeLeftoverVolumes(context.Background(), daemon, []string{"scratch"})
	assert.NilError(t, err)
	assert.Equal(t, volumes.Refused["scratch"], "volume is in use")
	assert.Equal(t, volumes.Size, int64(0))

	images, err := removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.NilError(t, err)
	assert.Equal(t, images.Refused["old"], "conflict")
	assert.Equal(t, len(images.Removed), 0)
}

// While an operation runs, an image just pulled or a volume between two containers is
// held by nothing: nothing is offered and nothing is deleted.
func TestNothingIsOfferedOrDeletedWhileAnOperationRuns(t *testing.T) {
	daemon := aBox(t)
	end, err := Begin("jellyfin", "update")
	assert.NilError(t, err)
	defer end()

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, report.Held, CleanupHeldBusy)
	assert.Equal(t, len(report.Images)+len(report.Volumes), 0)

	_, err = removeLeftoverVolumes(context.Background(), daemon, []string{"scratch"})
	assert.ErrorIs(t, err, ErrCleanupHeld{Reason: CleanupHeldBusy})
	_, err = removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.ErrorIs(t, err, ErrCleanupHeld{Reason: CleanupHeldBusy})
	assert.Equal(t, len(daemon.images)+len(daemon.volumes), 0)
}

// A compose file that does not load claims nobody knows what.
func TestNothingIsOfferedOrDeletedWhenAnAppCannotBeRead(t *testing.T) {
	daemon := aBox(t)
	appsProtection = func(context.Context) (cleanupProtection, error) {
		return cleanupProtection{}, errors.New("compose file of `odd`: yaml")
	}

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, report.Held, CleanupHeldUnreadable)
	assert.Equal(t, len(report.Images)+len(report.Volumes), 0)

	// the report names what could not be read: it is the only way to mend it
	assert.Assert(t, report.Detail != nil && strings.Contains(*report.Detail, "odd"), "%v", report.Detail)

	_, err = removeLeftoverVolumes(context.Background(), daemon, []string{"scratch"})
	var held ErrCleanupHeld
	assert.Assert(t, errors.As(err, &held))
	assert.Equal(t, held.Reason, CleanupHeldUnreadable)
	assert.Equal(t, len(daemon.volumes), 0)
}

// Between the moment a cleanup reads what the apps claim and the moment it deletes, an
// install of an app would take a volume back: until the cleanup ends, no operation starts.
func TestNoOperationStartsWhileACleanupRuns(t *testing.T) {
	end, err := beginCleanup()
	assert.NilError(t, err)

	_, err = Begin("immich", "install")
	var busy ErrAppBusy
	assert.Assert(t, errors.As(err, &busy))
	assert.Equal(t, busy.Running, "cleanup")
	// and a second cleanup waits for the first
	_, err = beginCleanup()
	assert.ErrorIs(t, err, ErrCleanupHeld{Reason: CleanupHeldBusy})

	end()
	done, err := Begin("immich", "install")
	assert.NilError(t, err)
	done()
}

// The move of the data of Docker counts the images before and after, with Docker stopped
// in between.
func TestNothingIsDeletedWhileTheDataOfDockerIsMoved(t *testing.T) {
	daemon := aBox(t)
	was := DockerMoveBusy
	DockerMoveBusy = func() bool { return true }
	t.Cleanup(func() { DockerMoveBusy = was })

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, report.Held, CleanupHeldBusy)

	_, err = removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.ErrorIs(t, err, ErrCleanupHeld{Reason: CleanupHeldBusy})
	_, err = pruneBuildCache(context.Background(), daemon)
	assert.ErrorIs(t, err, ErrCleanupHeld{Reason: CleanupHeldBusy})
	assert.Equal(t, len(daemon.images), 0)
	assert.Assert(t, daemon.pruned == nil)
}

// A build that runs is about to use the cache.
func TestTheBuildCacheIsKeptWhileAnOperationRuns(t *testing.T) {
	daemon := &fakeCleanupDaemon{}
	end, err := Begin("myapp", "deploy")
	assert.NilError(t, err)
	defer end()

	_, err = pruneBuildCache(context.Background(), daemon)
	assert.ErrorIs(t, err, ErrCleanupHeld{Reason: CleanupHeldBusy})
	assert.Assert(t, daemon.pruned == nil)
}

// An image another repository still names by digest loses its names and stays: it was
// not freed, and saying so beats a figure that is wrong.
func TestAnImageThatLingersIsNotCountedAsFreed(t *testing.T) {
	daemon := aBox(t)
	daemon.lingers = map[string]bool{"jf:old": true, "linuxserver/jellyfin:10.8": true}

	images, err := removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.NilError(t, err)
	assert.Equal(t, len(images.Removed), 0)
	assert.Equal(t, images.Size, int64(0))
	assert.Assert(t, strings.Contains(images.Refused["old"], "still referenced"), images.Refused["old"])
}

// Measuring every volume walks its files: a deletion of images does not ask for it.
func TestADeletionMeasuresOnlyWhatItDeletes(t *testing.T) {
	daemon := aBox(t)

	_, err := removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.NilError(t, err)
	assert.DeepEqual(t, daemon.kinds, []dockertypes.DiskUsageObject{dockertypes.ImageObject})

	_, err = removeLeftoverVolumes(context.Background(), daemon, []string{"scratch"})
	assert.NilError(t, err)
	assert.DeepEqual(t, daemon.kinds, []dockertypes.DiskUsageObject{dockertypes.VolumeObject})
}

func TestTheBuildCachePruneTakesAllOfItAndSaysWhatWasFreed(t *testing.T) {
	daemon := &fakeCleanupDaemon{}

	freed, err := pruneBuildCache(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, freed, int64(42))
	assert.Assert(t, daemon.pruned.All)
}

// appFolders points the apps' folder at a fresh one and Docker Compose at no stack: the
// state of an app whose containers are all gone.
func appFolders(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	wasPath, wasStacks, wasGit := config.AppInfo.AppsPath, ListComposeStacks, gitAppsDir
	config.AppInfo.AppsPath = root
	gitAppsDir = filepath.Join(t.TempDir(), "git_apps")
	ListComposeStacks = func(context.Context) ([]api.Stack, error) { return nil, nil }
	t.Cleanup(func() { config.AppInfo.AppsPath, ListComposeStacks, gitAppsDir = wasPath, wasStacks, wasGit })

	return root
}

func writeCompose(t *testing.T, root, app, text string) {
	t.Helper()
	assert.NilError(t, os.MkdirAll(filepath.Join(root, app), 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(root, app, "docker-compose.yml"), []byte(text), 0o600))
}

// An app between the two halves of an update, or waiting for its storage, has no
// container: Docker Compose does not list it, and its folder is all that says it is there.
func TestAnAppWithNoContainerStillClaimsItsImagesAndVolumes(t *testing.T) {
	root := appFolders(t)
	writeCompose(t, root, "immich", `name: immich
services:
  web:
    image: ghcr.io/immich-app/immich-server:v1
    volumes:
      - pgdata:/data
volumes:
  pgdata:
`)
	// a folder with no compose file still keeps the volumes labelled with its name
	assert.NilError(t, os.MkdirAll(filepath.Join(root, "empty"), 0o755))

	protection, err := appsProtection(context.Background())
	assert.NilError(t, err)

	_, claimed := protection.Images["ghcr.io/immich-app/immich-server:v1"]
	assert.Assert(t, claimed, "%v", protection.Images)
	_, declared := protection.Volumes["immich_pgdata"]
	assert.Assert(t, declared, "%v", protection.Volumes)
	for _, project := range []string{"immich", "empty"} {
		_, owned := protection.Projects[project]
		assert.Assert(t, owned, project)
	}
}

func TestAComposeFileThatDoesNotLoadIsAnError(t *testing.T) {
	root := appFolders(t)
	writeCompose(t, root, "odd", "services: [this is not a compose file")

	_, err := appsProtection(context.Background())
	assert.ErrorContains(t, err, "odd")
}

// With no folder of apps at all, every image would belong to nobody.
func TestAMissingAppsFolderIsAnError(t *testing.T) {
	root := appFolders(t)
	config.AppInfo.AppsPath = filepath.Join(root, "gone")

	_, err := appsProtection(context.Background())
	assert.Assert(t, err != nil)
}

// An app built from a repository keeps its compose file in its clone, not among the apps.
func TestAnAppBuiltFromARepositoryClaimsWhatItsCloneDeclares(t *testing.T) {
	appFolders(t)
	clone := t.TempDir()
	assert.NilError(t, os.WriteFile(filepath.Join(clone, "docker-compose.yml"), []byte(`name: myapp
services:
  web:
    build: .
    volumes:
      - data:/data
volumes:
  data:
`), 0o600))
	assert.NilError(t, os.MkdirAll(gitAppsDir, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(gitAppsDir, "myapp.json"), []byte(`{"name":"myapp","dir":`+strconv.Quote(clone)+`}`), 0o600))

	protection, err := appsProtection(context.Background())
	assert.NilError(t, err)

	_, owned := protection.Projects["myapp"]
	assert.Assert(t, owned)
	_, declared := protection.Volumes["myapp_data"]
	assert.Assert(t, declared, "%v", protection.Volumes)
}

// A service that sets both `network_mode` and `networks` is a file compose refuses, and
// the app runs all the same: it was started before the rule, or by another tool. One such
// app held the whole cleanup on a real box. What it claims is still written in its file.
func TestAnAppComposeWouldRefuseStillClaimsWhatItsFileDeclares(t *testing.T) {
	root := appFolders(t)
	writeCompose(t, root, "qbittorrent", `name: qbittorrent
services:
  app:
    image: linuxserver/qbittorrent:5.0
    network_mode: bridge
    networks:
      - default
    volumes:
      - config:/config
volumes:
  config:
`)

	// the strict load refuses it, which is what the rest of the service sees
	_, err := LoadComposeAppFromConfigFile("qbittorrent", filepath.Join(root, "qbittorrent", "docker-compose.yml"))
	assert.ErrorContains(t, err, "mutually exclusive")

	protection, err := appsProtection(context.Background())
	assert.NilError(t, err)
	_, claimed := protection.Images["docker.io/linuxserver/qbittorrent:5.0"]
	assert.Assert(t, claimed, "%v", protection.Images)
	_, declared := protection.Volumes["qbittorrent_config"]
	assert.Assert(t, declared, "%v", protection.Volumes)
}

// The folder of an app that is gone: no stack, no container, and a compose file that
// still claims an image. It is listed, and listed even when its file cannot be read,
// since removing it is then the way out.
func TestAFolderNoContainerGoesWithIsListedEvenWhenItCannotBeRead(t *testing.T) {
	root := appFolders(t)
	writeCompose(t, root, "gone", "services: [this is not a compose file")
	writeCompose(t, root, "jellyfin", "name: jellyfin\nservices:\n  web:\n    image: jellyfin/jellyfin\n")
	ListComposeStacks = func(context.Context) ([]api.Stack, error) {
		return []api.Stack{{ID: "jellyfin", ConfigFiles: filepath.Join(root, "jellyfin", "docker-compose.yml")}}, nil
	}

	report, err := dockerCleanup(context.Background(), &fakeCleanupDaemon{})
	assert.NilError(t, err)
	assert.Equal(t, report.Held, CleanupHeldUnreadable)
	// the app that has a container is not one, whatever its folder
	assert.DeepEqual(t, report.Orphans, []string{"gone"})
}

// An install has its folder before it has a container.
func TestNoFolderIsListedWhileAnOperationRuns(t *testing.T) {
	root := appFolders(t)
	writeCompose(t, root, "installing", "name: installing\nservices:\n  web:\n    image: nginx\n")
	end, err := Begin("installing", "install")
	assert.NilError(t, err)
	defer end()

	report, err := dockerCleanup(context.Background(), &fakeCleanupDaemon{})
	assert.NilError(t, err)
	assert.Equal(t, len(report.Orphans), 0)

	_, err = removeOrphanFolders(context.Background(), &fakeCleanupDaemon{}, []string{"installing"})
	assert.ErrorIs(t, err, ErrCleanupHeld{Reason: CleanupHeldBusy})
}

// Moved aside, never deleted, and only a name that is an orphan right now: a path, or the
// folder of an app that has a container, is refused and nothing of it moves.
func TestAnOrphanFolderIsMovedAsideAndNothingElseIs(t *testing.T) {
	root := filepath.Join(appFolders(t))
	writeCompose(t, root, "gone", "name: gone\nservices:\n  web:\n    image: nginx\n")
	writeCompose(t, root, "jellyfin", "name: jellyfin\nservices:\n  web:\n    image: jellyfin/jellyfin\n")
	ListComposeStacks = func(context.Context) ([]api.Stack, error) {
		return []api.Stack{{ID: "jellyfin", ConfigFiles: filepath.Join(root, "jellyfin", "docker-compose.yml")}}, nil
	}

	result, err := removeOrphanFolders(context.Background(), &fakeCleanupDaemon{}, []string{"gone", "jellyfin", "../gone", "nothing"})
	assert.NilError(t, err)
	assert.DeepEqual(t, result.Removed, []string{"gone"})
	assert.Equal(t, len(result.Refused), 3)

	_, err = os.Stat(filepath.Join(root, "gone"))
	assert.Assert(t, os.IsNotExist(err))
	_, err = os.Stat(filepath.Join(root, "jellyfin", "docker-compose.yml"))
	assert.NilError(t, err)
	moved, err := filepath.Glob(filepath.Join(removedAppsPath(), "gone-*", "docker-compose.yml"))
	assert.NilError(t, err)
	assert.Equal(t, len(moved), 1, "the compose file is kept, moved aside")

	// and what the folder claimed is nobody's now
	protection, err := appsProtection(context.Background())
	assert.NilError(t, err)
	_, claimed := protection.Projects["gone"]
	assert.Assert(t, !claimed)
}

// CasaOS#305: the image of a container started outside the apps, by hand or by compose,
// was offered as no app's while the container ran it. The daemon's count of an image's
// containers does not decide: the containers are read, and the image any of them runs,
// stopped or not, is never offered and never reaches the daemon.
func TestAnImageAContainerRunsIsNeverOffered(t *testing.T) {
	daemon := aBox(t)
	// no installed app names it, and the daemon counts no container for it
	daemon.usage.Images = append(daemon.usage.Images,
		&image.Summary{ID: "sha256:webui", RepoTags: []string{"open-webui-rollback:2026-11-08"}, Size: 5_830_000_000})
	daemon.containers = []container.Summary{stoppedContainer("sha256:webui")}

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.DeepEqual(t, ids(report.Images), []string{"old"})
	assert.Assert(t, daemon.allListed, "a stopped container holds its image too")

	images, err := removeLeftoverImages(context.Background(), daemon, []string{"sha256:webui"})
	assert.NilError(t, err)
	assert.Equal(t, len(images.Removed), 0)
	assert.Equal(t, images.Refused["sha256:webui"], "not a leftover any more")
	assert.Equal(t, len(daemon.images), 0)
}

// A container can mount another image's files (`--mount type=image`): that image is held
// too, though the container runs another one. The mount names it as it was written, so it
// is looked up by that name; a name no image goes by any more holds nothing.
func TestAnImageAContainerMountsIsNeverOffered(t *testing.T) {
	daemon := aBox(t)
	daemon.usage.Images = append(daemon.usage.Images,
		&image.Summary{ID: "sha256:assets", RepoTags: []string{"assets:1", "assets:latest"}, Size: 100})
	daemon.refs = map[string]string{"assets:1": "sha256:assets"}
	daemon.containers = []container.Summary{stoppedContainer("sha256:any",
		container.MountPoint{Type: mount.TypeImage, Name: "assets:1", Destination: "/assets"},
		container.MountPoint{Type: mount.TypeImage, Name: "gone:1", Destination: "/gone"})}

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.DeepEqual(t, ids(report.Images), []string{"old"})

	result, err := removeLeftoverImages(context.Background(), daemon, []string{"sha256:assets"})
	assert.NilError(t, err)
	assert.Equal(t, len(result.Removed), 0)
	// none of its names was taken off
	assert.Equal(t, len(daemon.images), 0)

	// what a mounted name is cannot be told: nothing is offered
	daemon.inspectErr = errors.New("the daemon went away")
	_, err = dockerCleanup(context.Background(), daemon)
	assert.ErrorContains(t, err, "went away")
}

// CasaOS#306: a folder bound into a container is no volume to Docker, so a volume whose
// data a container reaches by its path counts no container, and `docker volume rm`, not
// forced, deletes that data under the running container (seen on Docker 29). A volume is
// offered only when no container binds its folder, a folder inside it, or the volume's own
// folder around `_data`, the paths compared once their links are followed. A wider bind (the
// folder of all volumes, `/`), as a backup or monitoring app has, holds none of them.
func TestAVolumeWhoseFolderAContainerBindsIsNeverOffered(t *testing.T) {
	root := t.TempDir()
	own := filepath.Join(root, "volumes", "open-webui")
	data := filepath.Join(own, "_data")
	assert.NilError(t, os.MkdirAll(filepath.Join(data, "uploads"), 0o755))
	link := filepath.Join(root, "link")
	assert.NilError(t, os.Symlink(data, link))
	// a name that starts like its own folder is another folder
	sibling := own + "-old"
	assert.NilError(t, os.MkdirAll(sibling, 0o755))
	// removing a local volume deletes its whole own folder, not just `_data`
	beside := filepath.Join(own, "_data-old")
	assert.NilError(t, os.MkdirAll(beside, 0o755))

	for name, c := range map[string]struct {
		mount container.MountPoint
		left  bool
	}{
		"its folder":                        {aBind(data), false},
		"its folder, with a trailing slash": {aBind(data + "/"), false},
		"a folder inside it":                {aBind(filepath.Join(data, "uploads")), false},
		"the volume's own folder":           {aBind(own), false},
		"a folder beside its data":          {aBind(beside), false},
		"its folder through a link":         {aBind(link), false},
		"a gone folder in it, via a link":   {aBind(filepath.Join(link, "gone")), false},
		"the folder of all volumes":         {aBind(filepath.Join(root, "volumes")), true},
		"the root":                          {aBind("/"), true},
		"the volume by its name":            {container.MountPoint{Type: mount.TypeVolume, Name: "open-webui"}, false},
		"a folder whose name starts alike":  {aBind(sibling), true},
		"a folder elsewhere":                {aBind(t.TempDir()), true},
		"another volume by its name":        {container.MountPoint{Type: mount.TypeVolume, Name: "open-webui2"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			daemon := aBox(t)
			webui := aVolume("open-webui", 0, nil)
			webui.Mountpoint = data
			daemon.usage.Volumes = []*volume.Volume{webui}
			daemon.containers = []container.Summary{stoppedContainer("sha256:any", c.mount)}

			report, err := dockerCleanup(context.Background(), daemon)
			assert.NilError(t, err)
			assert.Equal(t, len(report.Volumes) == 1, c.left, "%v", report.Volumes)

			result, err := removeLeftoverVolumes(context.Background(), daemon, []string{"open-webui"})
			assert.NilError(t, err)
			assert.Equal(t, len(daemon.volumes) == 1, c.left, "%v", result.Refused)
		})
	}
}

// The folder around a volume's data is the volume's own only when the data sits in `_data`,
// as the local driver lays it out: a mount point elsewhere has no such folder, and a bind
// of what holds it holds nothing.
func TestOnlyAVolumeInDataHasAFolderOfItsOwn(t *testing.T) {
	daemon := aBox(t)
	parent := t.TempDir()
	elsewhere := aVolume("plugin-made", 0, nil)
	elsewhere.Mountpoint = filepath.Join(parent, "plugin-made")
	daemon.usage.Volumes = []*volume.Volume{elsewhere}
	daemon.containers = []container.Summary{stoppedContainer("sha256:any", aBind(parent))}

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Volumes), 1, "%v", report.Volumes)
}

// A path is followed as the kernel follows it: a link first, then `..` from where the link
// leads. Docker hands an o=bind volume's device to the mount as written, so `alias/../w`
// with alias leading to real/child is real/w, not the w beside alias.
func TestAVolumeReachedThroughALinkThenDotDotIsHeld(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "real", "w", "_data")
	assert.NilError(t, os.MkdirAll(data, 0o755))
	assert.NilError(t, os.MkdirAll(filepath.Join(root, "real", "child"), 0o755))
	assert.NilError(t, os.Symlink(filepath.Join(root, "real", "child"), filepath.Join(root, "alias")))

	daemon := aBox(t)
	w := aVolume("w", 0, nil)
	w.Mountpoint = data
	v := aVolume("v", 1, nil)
	v.Options = map[string]string{"type": "none", "o": "bind", "device": root + "/alias/../w/_data"}
	daemon.usage.Volumes = []*volume.Volume{w, v}
	daemon.containers = []container.Summary{stoppedContainer("sha256:any", container.MountPoint{Type: mount.TypeVolume, Name: "v"})}

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Volumes), 0, "%v", report.Volumes)

	// the folder the link leads to removed since: the link is still followed, and `..`
	// still taken from where it leads
	assert.NilError(t, os.Remove(filepath.Join(root, "real", "child")))
	report, err = dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Volumes), 0, "%v", report.Volumes)
}

// Docker takes a relative device as written and mounts it from the daemon's folder, `/`
// (seen on Docker 29.10.1): `tmp/x/_data` is `/tmp/x/_data`.
func TestAVolumeReachedThroughARelativeDeviceIsHeld(t *testing.T) {
	data := filepath.Join(t.TempDir(), "w", "_data")
	assert.NilError(t, os.MkdirAll(data, 0o755))

	daemon := aBox(t)
	w := aVolume("w", 0, nil)
	w.Mountpoint = data
	v := aVolume("v", 1, nil)
	v.Options = map[string]string{"type": "none", "o": "bind", "device": strings.TrimPrefix(data, "/")}
	daemon.usage.Volumes = []*volume.Volume{w, v}
	daemon.containers = []container.Summary{stoppedContainer("sha256:any", container.MountPoint{Type: mount.TypeVolume, Name: "v"})}

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Volumes), 0, "%v", report.Volumes)
}

// A volume made to bind a folder (driver_opts o=bind) keeps its data in that folder.
func TestAVolumeBoundToAFolderAContainerBindsIsNeverOffered(t *testing.T) {
	daemon := aBox(t)
	device := t.TempDir()
	bound := aVolume("webui-data", 0, nil)
	bound.Mountpoint = filepath.Join(t.TempDir(), "_data")
	bound.Options = map[string]string{"type": "none", "o": "bind", "device": device}
	daemon.usage.Volumes = []*volume.Volume{bound}
	daemon.containers = []container.Summary{stoppedContainer("sha256:any", aBind(device))}

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Volumes), 0, "%v", report.Volumes)
}

// What the containers hold cannot be told: nothing is offered and nothing is deleted.
func TestNothingIsOfferedOrDeletedWhenTheContainersCannotBeRead(t *testing.T) {
	daemon := aBox(t)
	daemon.listErr = errors.New("the daemon went away")

	_, err := dockerCleanup(context.Background(), daemon)
	assert.ErrorContains(t, err, "went away")
	_, err = removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.ErrorContains(t, err, "went away")
	_, err = removeLeftoverVolumes(context.Background(), daemon, []string{"scratch"})
	assert.ErrorContains(t, err, "went away")
	assert.Equal(t, len(daemon.images)+len(daemon.volumes), 0)
}

// The list a deletion is handed can be minutes old, and a container made since holds what
// it named: each deletion reads the containers again right before it asks the daemon.
func TestAContainerMadeSinceTheListKeepsWhatItHolds(t *testing.T) {
	daemon := aBox(t)
	daemon.later = []container.Summary{stoppedContainer("old")}

	images, err := removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.NilError(t, err)
	assert.Equal(t, len(images.Removed), 0)
	assert.Assert(t, strings.Contains(images.Refused["old"], "container"), images.Refused["old"])
	assert.Equal(t, len(daemon.images), 0)

	daemon = aBox(t)
	daemon.later = []container.Summary{stoppedContainer("sha256:any", container.MountPoint{Type: mount.TypeVolume, Name: "scratch"})}

	volumes, err := removeLeftoverVolumes(context.Background(), daemon, []string{"scratch"})
	assert.NilError(t, err)
	assert.Equal(t, len(volumes.Removed), 0)
	assert.Assert(t, strings.Contains(volumes.Refused["scratch"], "container"), volumes.Refused["scratch"])
	assert.Equal(t, len(daemon.volumes), 0)
}

// A folder of the apps that a container binds, by hand or under another stack's name, is
// not left behind: it is neither listed nor moved.
func TestAFolderAContainerBindsIsNoOrphan(t *testing.T) {
	root := appFolders(t)
	writeCompose(t, root, "gone", "name: gone\nservices:\n  web:\n    image: nginx\n")
	writeCompose(t, root, "byhand", "name: byhand\nservices:\n  web:\n    image: nginx\n")
	daemon := &fakeCleanupDaemon{containers: []container.Summary{stoppedContainer("sha256:any", aBind(filepath.Join(root, "byhand", "config")))}}

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.DeepEqual(t, report.Orphans, []string{"gone"})

	result, err := removeOrphanFolders(context.Background(), daemon, []string{"byhand"})
	assert.NilError(t, err)
	assert.Equal(t, len(result.Removed), 0)
	_, err = os.Stat(filepath.Join(root, "byhand", "docker-compose.yml"))
	assert.NilError(t, err)

	// what the containers hold cannot be told: the report says so rather than an empty
	// list, and no folder is moved
	daemon.listErr = errors.New("the daemon went away")
	_, err = dockerCleanup(context.Background(), daemon)
	assert.ErrorContains(t, err, "went away")
	_, err = removeOrphanFolders(context.Background(), daemon, []string{"gone"})
	assert.ErrorContains(t, err, "went away")
	_, err = os.Stat(filepath.Join(root, "gone", "docker-compose.yml"))
	assert.NilError(t, err)
}

// A backup or monitoring app that binds the folder of all the apps, or `/`, sees every app
// folder but holds none of them: the folders no container goes with are still listed and
// moved aside.
func TestABindAroundTheAppsFoldersHoldsNoneOfThem(t *testing.T) {
	root := appFolders(t)
	writeCompose(t, root, "gone", "name: gone\nservices:\n  web:\n    image: nginx\n")
	daemon := &fakeCleanupDaemon{containers: []container.Summary{stoppedContainer("sha256:any", aBind(root), aBind("/"))}}

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.DeepEqual(t, report.Orphans, []string{"gone"})

	result, err := removeOrphanFolders(context.Background(), daemon, []string{"gone"})
	assert.NilError(t, err)
	assert.DeepEqual(t, result.Removed, []string{"gone"})
}

// A volume made to bind a folder (o=bind) shows that folder to a container that mounts it
// by its name: when the folder is another volume's data, or the folder of an app, that is
// held too, though Docker counts nothing for it.
func TestWhatAVolumeMountedByNameBindsIsHeld(t *testing.T) {
	root := appFolders(t)
	writeCompose(t, root, "config-of", "name: config-of\nservices:\n  web:\n    image: nginx\n")

	daemon := aBox(t)
	data := filepath.Join(t.TempDir(), "volumes", "w", "_data")
	assert.NilError(t, os.MkdirAll(data, 0o755))
	w := aVolume("w", 0, nil)
	w.Mountpoint = data
	v := aVolume("v", 1, nil)
	v.Options = map[string]string{"type": "none", "o": "bind", "device": data}
	app := aVolume("app-config", 1, nil)
	app.Options = map[string]string{"type": "none", "o": "rbind", "device": filepath.Join(root, "config-of")}
	daemon.usage.Volumes = []*volume.Volume{w, v, app}
	daemon.containers = []container.Summary{stoppedContainer("sha256:any",
		container.MountPoint{Type: mount.TypeVolume, Name: "v"}, container.MountPoint{Type: mount.TypeVolume, Name: "app-config"})}

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Volumes), 0, "%v", report.Volumes)
	assert.Equal(t, len(report.Orphans), 0, "%v", report.Orphans)

	_, err = removeLeftoverVolumes(context.Background(), daemon, []string{"w"})
	assert.NilError(t, err)
	assert.Equal(t, len(daemon.volumes), 0)

	// the volumes they mount cannot be read: nothing is offered
	daemon.volumeListErr = errors.New("no volume list")
	_, err = dockerCleanup(context.Background(), daemon)
	assert.ErrorContains(t, err, "no volume list")
}

// A folder is checked again right before it is moved: a container that binds it since the
// list was drawn keeps it where it is.
func TestAFolderAContainerBindsSinceTheListStays(t *testing.T) {
	root := appFolders(t)
	writeCompose(t, root, "gone", "name: gone\nservices:\n  web:\n    image: nginx\n")
	daemon := &fakeCleanupDaemon{later: []container.Summary{stoppedContainer("sha256:any", aBind(filepath.Join(root, "gone", "data")))}}

	result, err := removeOrphanFolders(context.Background(), daemon, []string{"gone"})
	assert.NilError(t, err)
	assert.Equal(t, len(result.Removed), 0)
	assert.Assert(t, strings.Contains(result.Refused["gone"], "container"), result.Refused["gone"])
	_, err = os.Stat(filepath.Join(root, "gone", "docker-compose.yml"))
	assert.NilError(t, err)
}
