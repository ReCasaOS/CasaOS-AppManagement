package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"github.com/containerd/platforms"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"gotest.tools/v3/assert"
)

// copyRig is the gate rig's app "web" with one covered bind, data/db reading v1.
type copyRig struct {
	*gateRig
	db         string
	oldCompose string
	newCompose string
}

func newCopyRig(t *testing.T) copyRig {
	t.Helper()
	r := newGateRig(t, nil)

	root := t.TempDir()
	wasData, wasLinks, wasVolumes := appDataRoot, beforeUpdateLinkRoots, dockerVolumesRoot
	t.Cleanup(func() { appDataRoot, beforeUpdateLinkRoots, dockerVolumesRoot = wasData, wasLinks, wasVolumes })
	appDataRoot = filepath.Join(root, "AppData")
	beforeUpdateLinkRoots = []string{filepath.Join(root, "mnt")}
	dockerVolumesRoot = func(context.Context) (string, error) { return filepath.Join(root, "docker", "volumes"), nil }

	data := filepath.Join(appDataRoot, "web", "data")
	assert.NilError(t, os.MkdirAll(data, 0o755))
	db := filepath.Join(data, "db")
	assert.NilError(t, os.WriteFile(db, []byte("v1"), 0o600))

	volumes := "    volumes:\n      - " + data + ":/data\n"
	c := copyRig{
		gateRig:    r,
		db:         db,
		oldCompose: "name: web\nservices:\n  app:\n    image: app:latest\n" + volumes,
		newCompose: "name: web\nservices:\n  app:\n    image: app:latest\n" + volumes + "    environment:\n      VERSION: \"2\"\n",
	}
	assert.NilError(t, os.WriteFile(r.composeFile, []byte(c.oldCompose), 0o600))
	app, err := LoadComposeAppFromConfigFile("web", r.composeFile)
	assert.NilError(t, err)
	r.app = app
	// the new version writes its data as it starts
	r.compose.onNext = func() { assert.NilError(t, os.WriteFile(db, []byte("v2"), 0o600)) }

	return c
}

func (c copyRig) read(t *testing.T, path string) string {
	t.Helper()
	text, err := os.ReadFile(path)
	assert.NilError(t, err)
	return string(text)
}

func TestAFailedUpdatePutsTheDataBack(t *testing.T) {
	r := newCopyRig(t)
	r.compose.failNext = errors.New("the new version would not start")
	// the put back, in the order of the compose calls
	wasCopy := copyTreeInto
	t.Cleanup(func() { copyTreeInto = wasCopy })
	copyTreeInto = func(ctx context.Context, src, dst string, dir int, name string) error {
		if dst == filepath.Dir(r.db) {
			r.compose.calls = append(r.compose.calls, "put back")
		}
		return wasCopy(ctx, src, dst, dir, name)
	}

	err := r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired)
	assert.ErrorContains(t, err, "would not start")

	assert.DeepEqual(t, r.compose.calls, []string{"stop", "create next", "stop", "put back", "create old", "start"})
	assert.Equal(t, r.read(t, r.db), "v1")
	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)
	// stopped for the copy, then the new version stopped for the put back
	assert.Equal(t, r.compose.stops, 2)
	last := r.compose.created[len(r.compose.created)-1]
	_, next := last.Services["app"].Environment["VERSION"]
	assert.Assert(t, !next, "the old definition was not brought back")
	assert.Equal(t, r.compose.started, 1)
}

func TestAnUpdateNotConfirmedKeepsItsData(t *testing.T) {
	r := newCopyRig(t)
	r.compose.failNext = fmt.Errorf("compose app `web` was started but %w", errUpNotConfirmed)

	err := r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired)
	assert.Assert(t, errors.Is(err, errUpNotConfirmed), "%v", err)

	assert.Equal(t, r.read(t, r.db), "v2")
	assert.Equal(t, r.read(t, r.composeFile), r.newCompose)
	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, m != nil, "no copy kept")
	assert.Equal(t, r.read(t, filepath.Join(beforeUpdateDir("web"), m.Entries[0].Copy, "db")), "v1")
	// the compose file it keeps is the one the update replaced, not the update's
	assert.Equal(t, r.read(t, filepath.Join(beforeUpdateDir("web"), m.Files[0].Copy)), r.oldCompose)
	// the image the app ran is held for the copy, by service
	assert.DeepEqual(t, m.Images, map[string]string{"app": "sha256:old"})
	assert.Equal(t, r.daemon.tags["recasaos-before-update/web:app-"+m.Stamp], "sha256:old")
}

// A second update releases the first copy's tags once its own copy is complete.
func TestAnUpdateReleasesThePreviousCopysTags(t *testing.T) {
	r := newCopyRig(t)
	first, err := takeBeforeUpdateCopy(context.Background(), r.daemon, r.app, []BackupEntry{{Kind: BackupKindBind, Path: filepath.Dir(r.db)}}, nil, "", "", nil, false, "")
	assert.NilError(t, err)
	assert.NilError(t, holdBeforeUpdateImages(context.Background(), r.daemon, "web", map[string]string{"app": "sha256:older"}, first.Stamp))
	wasClock := backupClock
	t.Cleanup(func() { backupClock = wasClock })
	later := first.TakenAt.Add(time.Second)
	backupClock = func() time.Time { return later }

	assert.NilError(t, r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired))

	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, m.Stamp != first.Stamp)
	held := []string{}
	for tag := range r.daemon.tags {
		if strings.HasPrefix(tag, "recasaos-before-update/") {
			held = append(held, tag)
		}
	}
	assert.DeepEqual(t, held, []string{"recasaos-before-update/web:app-" + m.Stamp})
}

// heldTags is the tags that hold a copy's images, sorted.
func heldTags(d *fakeTagger) []string {
	held := []string{}
	for tag := range d.tags {
		if strings.HasPrefix(tag, beforeUpdateRepoRoot) {
			held = append(held, tag)
		}
	}
	sort.Strings(held)

	return held
}

// CasaOS#310: compose recreated nothing for redis, whose index had moved for another platform
// only, so redis kept the image the previous copy held, with that copy's tag as its only name.
// Docker refuses to delete the last name of an image a container uses, so every update left one
// more tag behind. The new copy names what the app runs before the previous one's tags go, and
// a tag an earlier release could not take goes too. Nothing is ever forced.
func TestAnImageTheAppStillRunsKeepsOnlyTheNewCopysTag(t *testing.T) {
	r := newCopyRig(t)
	r.daemon.dockerRules = true
	first, err := takeBeforeUpdateCopy(context.Background(), r.daemon, r.app, []BackupEntry{{Kind: BackupKindBind, Path: filepath.Dir(r.db)}}, nil, "", "", nil, false, "")
	assert.NilError(t, err)
	// the container runs sha256:old; the pull moved app:latest to sha256:new
	assert.NilError(t, holdBeforeUpdateImages(context.Background(), r.daemon, "web", map[string]string{"app": "sha256:old"}, first.Stamp))
	// left by a release Docker refused before this fix: no copy is kept for it
	r.daemon.tags["recasaos-before-update/web:app-20261101T000000.000Z"] = "sha256:older"
	wasClock := backupClock
	t.Cleanup(func() { backupClock = wasClock })
	backupClock = func() time.Time { return first.TakenAt.Add(time.Second) }

	assert.NilError(t, r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired))

	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.DeepEqual(t, heldTags(r.daemon), []string{"recasaos-before-update/web:app-" + m.Stamp})
	assert.Equal(t, r.daemon.tags["recasaos-before-update/web:app-"+m.Stamp], "sha256:old")
	for _, options := range r.daemon.removed {
		assert.Assert(t, !options.Force)
	}
}

// A copy whose images could not be tagged keeps them by the previous copy's tags until a later
// copy tags them: they may be the images' only names once no container uses them.
func TestTheTagsOfAnImageAKeptCopyNeedsStayUntilItHasItsOwn(t *testing.T) {
	r := newCopyRig(t)
	r.daemon.dockerRules = true // no container runs sha256:x
	ctx := context.Background()
	covered := []BackupEntry{{Kind: BackupKindBind, Path: filepath.Dir(r.db)}}
	held := map[string]string{"app": "sha256:x"}
	previous, err := takeBeforeUpdateCopy(ctx, r.daemon, r.app, covered, nil, "", "", held, false, "")
	assert.NilError(t, err)
	assert.NilError(t, holdBeforeUpdateImages(ctx, r.daemon, "web", held, previous.Stamp))
	wasClock := backupClock
	t.Cleanup(func() { backupClock = wasClock })
	backupClock = func() time.Time { return previous.TakenAt.Add(time.Second) }
	taken, err := takeBeforeUpdateCopy(ctx, r.daemon, r.app, covered, nil, "", "", held, false, "")
	assert.NilError(t, err)

	r.daemon.tagErr = errors.New("no space left on device")
	assert.Assert(t, holdBeforeUpdateImages(ctx, r.daemon, "web", held, taken.Stamp) != nil)
	assert.NilError(t, releaseStaleBeforeUpdateImages(ctx, r.daemon, "web"))
	assert.DeepEqual(t, heldTags(r.daemon), []string{"recasaos-before-update/web:app-" + previous.Stamp})
	// nor at the next start
	releaseOrphanBeforeUpdateImages(ctx, r.daemon, []string{"web"})
	assert.DeepEqual(t, heldTags(r.daemon), []string{"recasaos-before-update/web:app-" + previous.Stamp})

	r.daemon.tagErr = nil
	assert.NilError(t, holdBeforeUpdateImages(ctx, r.daemon, "web", held, taken.Stamp))
	releaseOrphanBeforeUpdateImages(ctx, r.daemon, []string{"web"})
	assert.DeepEqual(t, heldTags(r.daemon), []string{"recasaos-before-update/web:app-" + taken.Stamp})
}

// Copies that cannot be read: no tag goes, as any may name an image a copy needs.
func TestNoTagGoesWhileTheCopiesCannotBeRead(t *testing.T) {
	r := newCopyRig(t)
	ctx := context.Background()
	assert.NilError(t, holdBeforeUpdateImages(ctx, r.daemon, "web", map[string]string{"app": "sha256:x"}, "a stamp no copy holds"))
	assert.NilError(t, os.MkdirAll(BeforeUpdateRoot, 0o700))
	link := BeforeUpdateRoot + "-link"
	assert.NilError(t, os.Symlink(BeforeUpdateRoot, link))
	was := BeforeUpdateRoot
	t.Cleanup(func() { BeforeUpdateRoot = was })
	BeforeUpdateRoot = link

	assert.Assert(t, releaseStaleBeforeUpdateImages(ctx, r.daemon, "web") != nil)
	assert.Equal(t, len(heldTags(r.daemon)), 1)
}

// Another app whose name gives the same repository keeps its copy's tags.
func TestTheTagsOfAnotherAppsCopyStay(t *testing.T) {
	r := newCopyRig(t)
	r.daemon.dockerRules = true
	// "web-" holds its images in "web"'s repository
	assert.Equal(t, beforeUpdateRepo("web-"), beforeUpdateRepo("web"))
	other := &ComposeApp{Name: "web-", Services: r.app.Services}
	theirData := filepath.Join(appDataRoot, "web-", "data")
	assert.NilError(t, os.MkdirAll(theirData, 0o755))
	theirs, err := takeBeforeUpdateCopy(context.Background(), r.daemon, other, []BackupEntry{{Kind: BackupKindBind, Path: theirData}}, nil, "", "", nil, false, "")
	assert.NilError(t, err)
	assert.NilError(t, holdBeforeUpdateImages(context.Background(), r.daemon, "web-", map[string]string{"app": "sha256:theirs"}, theirs.Stamp))
	wasClock := backupClock
	t.Cleanup(func() { backupClock = wasClock })
	backupClock = func() time.Time { return theirs.TakenAt.Add(time.Second) }

	assert.NilError(t, r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired))

	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.DeepEqual(t, heldTags(r.daemon), []string{
		"recasaos-before-update/web:app-" + theirs.Stamp,
		"recasaos-before-update/web:app-" + m.Stamp,
	})
}

// A copy whose checksums cannot be put in place puts the previous one back. A release of stale
// tags in another app whose name gives the same repository, started meanwhile, waits for that
// and keeps the previous copy's tags.
func TestAReleaseWaitsForACopyPutBack(t *testing.T) {
	r := newCopyRig(t)
	r.daemon.dockerRules = true
	ctx := context.Background()
	other := &ComposeApp{Name: "web-", Services: r.app.Services}
	theirData := filepath.Join(appDataRoot, "web-", "data")
	assert.NilError(t, os.MkdirAll(theirData, 0o755))
	covered := []BackupEntry{{Kind: BackupKindBind, Path: theirData}}
	previous, err := takeBeforeUpdateCopy(ctx, r.daemon, other, covered, nil, "", "", nil, false, "")
	assert.NilError(t, err)
	assert.NilError(t, holdBeforeUpdateImages(ctx, r.daemon, "web-", map[string]string{"app": "sha256:theirs"}, previous.Stamp))
	wasClock, wasCommit := backupClock, commitStagedSum
	t.Cleanup(func() { backupClock, commitStagedSum = wasClock, wasCommit })
	backupClock = func() time.Time { return previous.TakenAt.Add(time.Second) }

	released := make(chan error, 1)
	commitStagedSum = func(func() error) error {
		go func() { released <- releaseStaleBeforeUpdateImages(ctx, r.daemon, "web") }()
		select { // it may not end while the swap is under way
		case err := <-released:
			released <- err
		case <-time.After(500 * time.Millisecond):
		}
		return errors.New("no space left on device")
	}
	_, err = takeBeforeUpdateCopy(ctx, r.daemon, other, covered, nil, "", "", nil, false, "")
	assert.Assert(t, errors.Is(err, errBeforeUpdateSumNotWritten), "%v", err)
	assert.NilError(t, <-released)

	m, err := readBeforeUpdateCopy("web-")
	assert.NilError(t, err)
	assert.Equal(t, m.Stamp, previous.Stamp)
	assert.DeepEqual(t, heldTags(r.daemon), []string{"recasaos-before-update/web:app-" + previous.Stamp})
}

// An update that brings no new image leaves the app running: its index moved for another
// platform only (CasaOS#310), or nothing moved at all. Its copy would only stop the app and
// start it again, and the gate would scan what already runs.
func TestAnUpdateThatBringsNoNewImageNeitherStopsNorCopies(t *testing.T) {
	for name, rig := range map[string]func(r copyRig){
		"the index moved for another platform": movedForAnotherPlatform,
		"nothing moved": func(r copyRig) {
			createdFrom(r, r.app)
			r.daemon.tags["app:latest"] = "sha256:old"
			// what compose labels an image the daemon gives no manifests for: its ID
			r.daemon.containers[0].Labels[api.ImageDigestLabel] = "sha256:old"
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCopyRig(t)
			rig(r)

			assert.NilError(t, r.app.pullAndApply(context.Background(), []byte(r.oldCompose), nil, true, copyRequired))

			assert.Equal(t, r.compose.stops, 0)
			assert.Equal(t, r.checks(), 0)
			_, statErr := os.Stat(beforeUpdateDir("web"))
			assert.Assert(t, os.IsNotExist(statErr), "a copy was made")
			assert.DeepEqual(t, heldTags(r.daemon), []string{})
			// brought up as every update is: a stopped app starts
			assert.DeepEqual(t, r.compose.calls, []string{"create old", "start"})
		})
	}
}

// movedForAnotherPlatform is redis' index as CasaOS#310 saw it: app:latest now names another index,
// which holds for this box's platform the very image the container was created from, as r.app
// defines it.
func movedForAnotherPlatform(r copyRig) {
	createdFrom(r, r.app)
	host := platforms.DefaultSpec()
	r.daemon.containers[0].ImageManifestDescriptor = &ocispec.Descriptor{Digest: "sha256:amd", Platform: &host}
	r.daemon.containers[0].Labels[api.ImageDigestLabel] = "sha256:amd"
	r.daemon.manifests = map[string][]image.ManifestSummary{"app:latest": {
		{ID: "sha256:att", Kind: image.ManifestKindAttestation, Available: true},
		{ID: "sha256:riscv", Kind: image.ManifestKindImage, ImageData: &image.ImageProperties{Platform: ocispec.Platform{OS: "linux", Architecture: "riscv64"}}},
		{ID: "sha256:amd", Kind: image.ManifestKindImage, Available: true, ImageData: &image.ImageProperties{Platform: host}},
	}}
}

// createdFrom makes the app's container as `up` created it from app: running, labelled with
// the configuration hash compose gave it, on the networks its service defines.
func createdFrom(r copyRig, app *ComposeApp) {
	hash, err := createdConfigHash("app", app.Services["app"])
	if err != nil {
		panic(err)
	}
	r.daemon.containers[0].Labels[api.ConfigHashLabel] = hash
	r.daemon.containers[0].State = container.StateRunning
	networks := map[string]*network.EndpointSettings{}
	for key := range app.Services["app"].Networks {
		networks[app.Networks[key].Name] = &network.EndpointSettings{}
	}
	r.daemon.containers[0].NetworkSettings = &container.NetworkSettingsSummary{Networks: networks}
}

// The update of an app nothing changed in, the way the Update button goes: its compose file
// written again from the file on disk and loaded again. It neither stops nor copies.
func TestUpdatingAnAppWhoseIndexMovedForAnotherPlatformOnly(t *testing.T) {
	r := newCopyRig(t)
	movedForAnotherPlatform(r)
	withUpdateService(t)
	hearUpdate(t)

	copied, err := r.app.UpdateNow(common.WithProperties(context.Background(), map[string]string{}), false)
	assert.NilError(t, err)
	assert.Assert(t, copied == nil)
	// compose recreates nothing, whatever moved the tag since the look
	assert.DeepEqual(t, r.compose.options, []api.CreateOptions{{Recreate: api.RecreateNever, RecreateDependencies: api.RecreateNever}})
	assert.Equal(t, r.compose.stops, 0)
	assert.Equal(t, r.checks(), 0)
	assert.DeepEqual(t, heldTags(r.daemon), []string{})
}

// An update that brought nothing new keeps the copy an earlier update left: the go-back it
// offers skips nothing, since nothing was recreated.
func TestAnUpdateThatBringsNothingNewKeepsThePreviousCopy(t *testing.T) {
	r, updated := updatedRig(t)
	r.app = updated
	movedForAnotherPlatform(r)
	withUpdateService(t)
	hearUpdate(t)
	r.compose.stops, r.compose.options = 0, nil

	copied, err := r.app.UpdateNow(common.WithProperties(context.Background(), map[string]string{}), false)
	assert.NilError(t, err)
	assert.Assert(t, copied == nil)
	assert.Equal(t, r.compose.stops, 0, "not the update that brings nothing new")
	_, statErr := os.Stat(beforeUpdateDir("web"))
	assert.NilError(t, statErr, "the previous copy was dropped")
	assert.Assert(t, len(heldTags(r.daemon)) > 0, "the previous copy's tags were dropped")
}

// A no-copy update that fails comes back on what runs: its recovery recreates nothing either.
func TestANoCopyUpdateThatFailsRecreatesNothingToComeBack(t *testing.T) {
	r := newCopyRig(t)
	movedForAnotherPlatform(r)
	withUpdateService(t)
	hearUpdate(t)
	r.compose.createErr = errors.New("the start failed")

	copied, err := r.app.UpdateNow(common.WithProperties(context.Background(), map[string]string{}), false)
	assert.ErrorContains(t, err, "the start failed")
	assert.Assert(t, copied == nil)
	assert.Equal(t, len(r.compose.options), 2, "the app was not brought back")
	for _, o := range r.compose.options {
		assert.Equal(t, o.Recreate, api.RecreateNever)
	}
}

// What compose may still make anew keeps the copy: a service built on this box, a network
// defined anew, an image pulled again as compose creates, an image a volume holds, a global
// variable changed since the container was made (its reapply failed: `up` gives the new value).
func TestAnUpdateThatMayBuildOrRenetworkStillCopies(t *testing.T) {
	same := func(text string) func(copyRig) string { return func(r copyRig) string { return r.oldCompose + text } }
	for name, c := range map[string]struct {
		running, next func(copyRig) string
		meanwhile     func(*testing.T, copyRig)
	}{
		"a service built here": {running: same("    build: .\n"), next: same("    build: .\n")},
		"a network defined anew": {running: same(""), next: same(
			"networks:\n  default:\n    driver_opts:\n      com.docker.network.driver.mtu: \"1400\"\n")},
		"pulled again as it is created": {running: same("    pull_policy: always\n"), next: same("    pull_policy: always\n")},
		"pulled again once a day":       {running: same("    pull_policy: daily\n"), next: same("    pull_policy: daily\n")},
		"a volume from an image": {
			running: same("      - type: image\n        source: app:latest\n        target: /img\n"),
			next:    same("      - type: image\n        source: app:latest\n        target: /img\n"),
		},
		"another number of replicas": {running: same("    scale: 2\n"), next: same("    scale: 2\n")},
		"a container off a network of its service": {running: same(""), next: same(""), meanwhile: func(_ *testing.T, r copyRig) {
			r.daemon.containers[0].NetworkSettings = nil
		}},
		// the update starts it, and what it does as it starts is what the copy is for
		"a stopped container": {running: same(""), next: same(""), meanwhile: func(_ *testing.T, r copyRig) {
			r.daemon.containers[0].State = container.StateExited
		}},
		"a global variable changed": {running: same(""), next: same(""), meanwhile: func(t *testing.T, _ copyRig) {
			global := config.Global
			config.Global = map[string]string{"TZ": "Europe/Paris"}
			t.Cleanup(func() { config.Global = global })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCopyRig(t)
			assert.NilError(t, os.WriteFile(r.composeFile, []byte(c.running(r)), 0o600))
			app, err := LoadComposeAppFromConfigFile("web", r.composeFile)
			assert.NilError(t, err)
			r.app = app
			movedForAnotherPlatform(r)
			if c.meanwhile != nil {
				c.meanwhile(t, r)
			}

			assert.NilError(t, r.app.pullAndApply(context.Background(), []byte(c.next(r)), nil, true, copyRequired))

			assert.Equal(t, r.compose.stops, 1)
			m, err := readBeforeUpdateCopy("web")
			assert.NilError(t, err)
			assert.Assert(t, m != nil, "no copy kept")
		})
	}
}

// What tells no new image from one: this box's manifest moved, the definition changed, a
// container compose did not label with an image digest. Each takes the copy as before.
func TestAnUpdateThatBringsANewImageStillCopies(t *testing.T) {
	host := platforms.DefaultSpec()
	amd := image.ManifestSummary{ID: "sha256:amd", Kind: image.ManifestKindImage, Available: true, ImageData: &image.ImageProperties{Platform: host}}
	amd2 := image.ManifestSummary{ID: "sha256:amd2", Kind: image.ManifestKindImage, Available: true, ImageData: &image.ImageProperties{Platform: host}}
	for name, c := range map[string]struct {
		manifests []image.ManifestSummary
		labelled  bool
		compose   func(copyRig) string
	}{
		"this box's image moved":        {[]image.ManifestSummary{amd2}, true, func(r copyRig) string { return r.oldCompose }},
		"the definition changed":        {[]image.ManifestSummary{amd}, true, func(r copyRig) string { return r.newCompose }},
		"no image digest label":         {[]image.ManifestSummary{amd}, false, func(r copyRig) string { return r.oldCompose }},
		"the daemon gives no manifests": {nil, true, func(r copyRig) string { return r.oldCompose }},
		// compose takes the first image for the platform, though the index still holds the old one
		"another image first for this platform": {[]image.ManifestSummary{amd2, amd}, true, func(r copyRig) string { return r.oldCompose }},
	} {
		t.Run(name, func(t *testing.T) {
			r := newCopyRig(t)
			createdFrom(r, r.app)
			if c.labelled { // Docker 28 records the manifest too
				r.daemon.containers[0].Labels[api.ImageDigestLabel] = "sha256:amd"
				r.daemon.containers[0].ImageManifestDescriptor = &ocispec.Descriptor{Digest: "sha256:amd", Platform: &host}
			}
			r.daemon.manifests = map[string][]image.ManifestSummary{"app:latest": c.manifests}

			assert.NilError(t, r.app.pullAndApply(context.Background(), []byte(c.compose(r)), nil, true, copyRequired))

			assert.Equal(t, r.compose.stops, 1)
			assert.Equal(t, r.checks(), 1)
			m, err := readBeforeUpdateCopy("web")
			assert.NilError(t, err)
			assert.Assert(t, m != nil, "no copy kept")
			// compose recreates as it decides
			assert.Equal(t, r.compose.options[len(r.compose.options)-1].Recreate, "")
		})
	}
}

func TestNoRoomStopsAnUpdateThatNeedsACopy(t *testing.T) {
	r := newCopyRig(t)
	diskOf = func(string) (string, int64, int64, error) { return "/DATA", 5 << 30, 100 << 30, nil }

	err := r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired)
	assert.Assert(t, errors.Is(err, ErrNoRoomForCopy), "%v", err)
	assert.ErrorContains(t, err, "free on /DATA")
	assert.ErrorContains(t, err, "must stay free")

	assert.Equal(t, len(r.compose.created), 0)
	assert.Equal(t, r.compose.started, 0)
	assert.Equal(t, r.compose.stops, 0)
	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)
	_, statErr := os.Stat(beforeUpdateDir("web"))
	assert.Assert(t, os.IsNotExist(statErr), "a copy was made")
	// the pulled image goes, never forced; the one the app runs stays
	assert.DeepEqual(t, r.daemon.calls, []string{"tag app:latest sha256:old", "remove sha256:new"})
	assert.DeepEqual(t, r.daemon.removed, []client.ImageRemoveOptions{{}})
	assert.Equal(t, r.daemon.tags["app:latest"], "sha256:old")
}

// The old compose file goes into the copy before it is complete: when that write fails, the
// previous copy is still the app's, its tags with it.
func TestACopyThatCannotKeepTheOldComposeKeepsThePreviousOne(t *testing.T) {
	r := newCopyRig(t)
	previous, err := takeBeforeUpdateCopy(context.Background(), r.daemon, r.app, []BackupEntry{{Kind: BackupKindBind, Path: filepath.Dir(r.db)}}, nil, "", "", nil, false, "")
	assert.NilError(t, err)
	assert.NilError(t, holdBeforeUpdateImages(context.Background(), r.daemon, "web", map[string]string{"app": "sha256:older"}, previous.Stamp))
	wasClock := backupClock
	t.Cleanup(func() { backupClock = wasClock })
	backupClock = func() time.Time { return previous.TakenAt.Add(time.Second) }

	wasCopy := copyTree
	t.Cleanup(func() { copyTree = wasCopy })
	copyTree = func(ctx context.Context, src, dst string) error {
		// the data goes first: a file where the compose files go stops their write
		newDir := filepath.Dir(filepath.Dir(dst))
		assert.NilError(t, os.WriteFile(filepath.Join(newDir, "compose"), nil, 0o600))
		return wasCopy(ctx, src, dst)
	}

	err = r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired)
	assert.ErrorContains(t, err, "the copy before the update could not be made")

	kept, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Equal(t, kept.Stamp, previous.Stamp)
	assert.Equal(t, r.daemon.tags["recasaos-before-update/web:app-"+previous.Stamp], "sha256:older")
	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)
	assert.DeepEqual(t, r.compose.calls, []string{"stop", "create old", "start"})
}

func TestNoRoomGoesOnWhenTheOwnerSaidSo(t *testing.T) {
	r := newCopyRig(t)
	diskOf = func(string) (string, int64, int64, error) { return "/DATA", 5 << 30, 100 << 30, nil }

	assert.NilError(t, r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyIfRoom))

	assert.Assert(t, r.compose.createdNext())
	assert.Equal(t, r.read(t, r.composeFile), r.newCompose)
	assert.Equal(t, r.compose.stops, 0)
	_, statErr := os.Stat(beforeUpdateDir("web"))
	assert.Assert(t, os.IsNotExist(statErr), "a copy was made")
}

// The owner was told the room could not be measured, and said to go on without a copy.
func TestARoomNotToldGoesOnWhenTheOwnerSaidSo(t *testing.T) {
	r := newCopyRig(t)
	diskOf = func(string) (string, int64, int64, error) { return "", 0, 0, os.ErrPermission }

	assert.NilError(t, r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyIfRoom))

	assert.Assert(t, r.compose.createdNext())
	assert.Equal(t, r.read(t, r.composeFile), r.newCompose)
	assert.Equal(t, r.compose.stops, 0)
	_, statErr := os.Stat(beforeUpdateDir("web"))
	assert.Assert(t, os.IsNotExist(statErr), "a copy was made")
}

func TestACopyThatFailsRestartsTheAppAsItWas(t *testing.T) {
	r := newCopyRig(t)
	previous, err := takeBeforeUpdateCopy(context.Background(), r.daemon, r.app, []BackupEntry{{Kind: BackupKindBind, Path: filepath.Dir(r.db)}}, nil, "", "", nil, false, "")
	assert.NilError(t, err)

	wasCopy := copyTree
	t.Cleanup(func() { copyTree = wasCopy })
	copyTree = func(context.Context, string, string) error { return errors.New("disk full") }

	err = r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired)
	assert.ErrorContains(t, err, "the copy before the update could not be made")
	assert.ErrorContains(t, err, "disk full")

	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)
	assert.Equal(t, r.read(t, r.db), "v1")
	// stopped for the copy, then brought back up on the old definition only
	assert.Equal(t, r.compose.stops, 1)
	assert.Equal(t, len(r.compose.created), 1)
	_, next := r.compose.created[0].Services["app"].Environment["VERSION"]
	assert.Assert(t, !next)
	assert.Equal(t, r.compose.started, 1)

	kept, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Equal(t, kept.Stamp, previous.Stamp)
}

// The checksums of the new copy cannot be put in place: told as such, and the previous copy is
// the app's again, not a new one without its checksums.
func TestACheckFileThatCannotBeWrittenKeepsThePreviousCopy(t *testing.T) {
	r := newCopyRig(t)
	previous, err := takeBeforeUpdateCopy(context.Background(), r.daemon, r.app, []BackupEntry{{Kind: BackupKindBind, Path: filepath.Dir(r.db)}}, nil, "", "", nil, false, "")
	assert.NilError(t, err)
	wasClock := backupClock
	t.Cleanup(func() { backupClock = wasClock })
	backupClock = func() time.Time { return previous.TakenAt.Add(time.Second) }
	// a folder where the checksums go: they cannot be renamed there
	sum := beforeUpdateSumPath("web")
	assert.NilError(t, os.Remove(sum))
	assert.NilError(t, os.MkdirAll(filepath.Join(sum, "x"), 0o700))

	err = r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired)
	assert.ErrorContains(t, err, "the copy's check file could not be written")
	assert.Assert(t, !strings.Contains(err.Error(), "could not be made"), "%v", err)

	kept, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, kept != nil)
	assert.Equal(t, kept.Stamp, previous.Stamp)
	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)
}

func TestASettingsSaveTakesNoCopy(t *testing.T) {
	r := newCopyRig(t)
	copies := 0
	wasCopy := copyTree
	t.Cleanup(func() { copyTree = wasCopy })
	copyTree = func(ctx context.Context, src, dst string) error { copies++; return wasCopy(ctx, src, dst) }

	assert.NilError(t, r.app.Apply(context.Background(), []byte(r.newCompose)))
	untilIdle(t, "web")

	assert.Assert(t, r.compose.createdNext(), "the settings were not applied")
	assert.Equal(t, copies, 0)
	assert.Equal(t, r.compose.stops, 0)
}

// A named volume is copied from where Docker keeps it, and put back there.
func TestANamedVolumeIsCopiedAndPutBack(t *testing.T) {
	r := newCopyRig(t)
	volumes, err := dockerVolumesRoot(context.Background())
	assert.NilError(t, err)
	data := filepath.Join(volumes, "web_db", "_data")
	assert.NilError(t, os.MkdirAll(data, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(data, "db"), []byte("v1"), 0o600))

	r.oldCompose = "name: web\nservices:\n  app:\n    image: app:latest\n    volumes:\n      - db:/data\nvolumes:\n  db: {}\n"
	r.newCompose = "name: web\nservices:\n  app:\n    image: app:latest\n    volumes:\n      - db:/data\n    environment:\n      VERSION: \"2\"\nvolumes:\n  db: {}\n"
	assert.NilError(t, os.WriteFile(r.composeFile, []byte(r.oldCompose), 0o600))
	app, err := LoadComposeAppFromConfigFile("web", r.composeFile)
	assert.NilError(t, err)
	r.app = app
	r.compose.onNext = func() { assert.NilError(t, os.WriteFile(filepath.Join(data, "db"), []byte("v2"), 0o600)) }
	r.compose.failNext = errors.New("the new version would not start")

	asked := []string{}
	was := beforeUpdateVolumeMountpoints
	t.Cleanup(func() { beforeUpdateVolumeMountpoints = was })
	beforeUpdateVolumeMountpoints = func(_ context.Context, _ string, names []string) map[string]string {
		asked = append(asked, names...)
		return map[string]string{"web_db": data}
	}

	err = r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired)
	assert.ErrorContains(t, err, "would not start")
	assert.DeepEqual(t, asked, []string{"web_db"})
	assert.Equal(t, r.read(t, filepath.Join(data, "db")), "v1")

	// a volume Docker cannot place: no copy, and the app is never stopped for one
	beforeUpdateVolumeMountpoints = func(context.Context, string, []string) map[string]string { return map[string]string{} }
	r.compose.stops = 0
	err = r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyIfRoom)
	assert.ErrorContains(t, err, "Docker cannot say where the volume")
	assert.Assert(t, !errors.Is(err, ErrNoRoomForCopy))
	assert.Equal(t, r.compose.stops, 0)
}

func TestThePolicyOfAnUpdate(t *testing.T) {
	wasList, wasGit := UpdateWithoutCopyPath, gitAppsDir
	t.Cleanup(func() { UpdateWithoutCopyPath, gitAppsDir = wasList, wasGit })
	UpdateWithoutCopyPath = filepath.Join(t.TempDir(), "update-without-copy.json")
	gitAppsDir = t.TempDir()

	app := &ComposeApp{Name: "web"}
	assert.Equal(t, app.beforeUpdatePolicy(false), copyRequired)
	assert.Equal(t, app.beforeUpdatePolicy(true), copyIfRoom)

	assert.NilError(t, UpdateWithoutCopy.Set("web", true))
	assert.Equal(t, app.beforeUpdatePolicy(false), copyNone)
	assert.NilError(t, UpdateWithoutCopy.Set("web", false))

	assert.NilError(t, os.WriteFile(gitAppFile("web", ".json"), []byte("{}"), 0o600))
	assert.Equal(t, app.beforeUpdatePolicy(false), copyNone)
}
