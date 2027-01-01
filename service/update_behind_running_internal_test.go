package service

import (
	"context"
	"os"
	"strings"
	"testing"

	dockertypes "github.com/docker/docker/api/types"
	"gotest.tools/v3/assert"
)

const syncthingApp = "name: syncthing\nservices:\n  syncthing:\n    image: %s\n" +
	"x-casaos:\n  main: syncthing\n  store_app_id: syncthing\n  author: ZimaOS Team\n  category: Productivity\n"

func syncthingOn(t *testing.T, image string) *ComposeApp {
	t.Helper()

	app, err := NewComposeAppFromYAML([]byte(strings.Replace(syncthingApp, "%s", image, 1)), true, true)
	assert.NilError(t, err)

	return app
}

// runs says which images the app's containers were created from, as a check finds them, and
// that the registries publish another image than the one running.
func runs(t *testing.T, app *ComposeApp, images ...string) {
	t.Helper()

	containers := []dockertypes.Container{}
	for _, image := range images {
		c := containerOf("syncthing", "sha256:"+image)
		c.Image = image
		containers = append(containers, c)
	}
	rememberRunning(app.Name, startedFrom(app, map[string][]dockertypes.Container{"syncthing": containers}))
	imageUpdates.Lock()
	imageUpdates.registry[app.Name] = true
	imageUpdates.Unlock()

	t.Cleanup(func() {
		imageUpdates.Lock()
		defer imageUpdates.Unlock()
		delete(imageUpdates.registry, app.Name)
		delete(imageUpdates.running, app.Name)
	})
}

// The report: Syncthing 2.1.7 became 1.29.0, which cannot read the configuration 2.x wrote.
// Another tool had moved the container and left the compose file on an older version, and only
// that file was compared with the store.
func TestAnUpdateNeverGoesBehindTheRunningVersion(t *testing.T) {
	const file = "linuxserver/syncthing:1.29.0"

	cases := []struct {
		name, file, store string
		running           []string
		offered           bool
	}{
		{"the store is ahead of the file only", "linuxserver/syncthing:1.28.0", file, []string{"linuxserver/syncthing:2.1.7"}, false},
		{"the store is on the file's version", file, file, []string{"linuxserver/syncthing:2.1.7"}, false},
		{"the store has caught up", file, "linuxserver/syncthing:2.1.7", []string{"linuxserver/syncthing:2.1.7"}, true},
		{"the store is ahead", file, "linuxserver/syncthing:2.2.0", []string{"linuxserver/syncthing:2.1.7"}, true},
		{"the same repository on another registry", file, file, []string{"lscr.io/linuxserver/syncthing:2.1.7"}, false},
		{"one replica of several is ahead", file, file, []string{"sha256:0123", "linuxserver/syncthing:2.1.7", file}, false},
		{"every replica counts", file, "linuxserver/syncthing:2.0.0", []string{"linuxserver/syncthing:1.30.0", "linuxserver/syncthing:2.1.7"}, false},

		{"the store is behind within the file's series", "linuxserver/syncthing:2.1", "linuxserver/syncthing:2.1.5", []string{"linuxserver/syncthing:2.1.7"}, false},
		{"replicas on a series and on a version of it", file, "linuxserver/syncthing:2.1.5", []string{"linuxserver/syncthing:2.1", "linuxserver/syncthing:2.1.7"}, false},
		{"the file names a digest alone", "linuxserver/syncthing@sha256:" + strings.Repeat("0", 64), file, []string{"linuxserver/syncthing:2.1.7"}, false},

		// what an update still does: a tag published again, and pairs that say nothing
		{"the file's version runs", file, file, []string{file}, true},
		{"an older version runs", file, file, []string{"linuxserver/syncthing:1.28.0"}, true},
		{"an image that lost its tag", file, file, []string{"sha256:0123"}, true},
		{"another repository", file, file, []string{"syncthing/syncthing:2.1.7"}, true},
		{"a word for a tag", "linuxserver/syncthing:latest", "linuxserver/syncthing:1.29.0", []string{"linuxserver/syncthing:2.1.7"}, true},
		{"the file names a whole series", "linuxserver/syncthing:2.1", "linuxserver/syncthing:2.1", []string{"linuxserver/syncthing:2.1.7"}, true},
		{"a whole series, written with a v", "linuxserver/syncthing:v2.1", "linuxserver/syncthing:v2.1", []string{"linuxserver/syncthing:2.1.7"}, true},
		{"a whole series of a variant", "linuxserver/syncthing:2-alpine", "linuxserver/syncthing:2-alpine", []string{"linuxserver/syncthing:2.1.7-alpine"}, true},
		{"a whole series, a variant of it runs", "linuxserver/syncthing:2.1", "linuxserver/syncthing:2.1", []string{"linuxserver/syncthing:2.1.7-alpine"}, true},
		{"a variant with a series of its own", "linuxserver/syncthing:2-alpine3", "linuxserver/syncthing:2-alpine3", []string{"linuxserver/syncthing:2-alpine3.20"}, true},
		{"a series of versions and of a variant", "linuxserver/syncthing:2-alpine3", "linuxserver/syncthing:2-alpine3", []string{"linuxserver/syncthing:2.1.7-alpine3.20"}, true},
		{"a variant with a series of its own, written with a v", "linuxserver/syncthing:v2-alpine3", "linuxserver/syncthing:v2-alpine3", []string{"linuxserver/syncthing:2-alpine3.20"}, true},
		{"the version before, in a series of a variant", "linuxserver/syncthing:2.1.6-alpine3", "linuxserver/syncthing:2.1.6-alpine3", []string{"linuxserver/syncthing:2.1.7-alpine3.20"}, false},
		{"a version of a variant", "linuxserver/syncthing:2.0-alpine", "linuxserver/syncthing:2.0-alpine", []string{"linuxserver/syncthing:2.1.7-alpine"}, false},
		{"an older series of a variant", "linuxserver/syncthing:1-alpine", "linuxserver/syncthing:1-alpine", []string{"linuxserver/syncthing:2.1.7-alpine"}, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app := syncthingOn(t, c.file)
			runs(t, app, c.running...)

			offered, reason, err := NewAppStoreManagement().IsUpdateAvailableWith(app, syncthingOn(t, c.store))
			assert.NilError(t, err)
			assert.Equal(t, offered, c.offered, reason)
			if c.name == "a word for a tag" {
				assert.Equal(t, targetImages(app, nil, syncthingOn(t, c.store))["syncthing"], c.file, "the store's version is not what this update installs")
			}
			if !c.offered {
				assert.Assert(t, strings.Contains(reason, c.store) && strings.Contains(reason, "syncthing:2.1.7"), reason)
			}
		})
	}
}

// The update of a git app writes its repository's file back, whatever the store names: a store
// ahead of the container says nothing about what gets installed.
func TestAGitAppIsComparedOnItsOwnFile(t *testing.T) {
	gitAppsIn(t)
	app := syncthingOn(t, "linuxserver/syncthing:1.29.0")
	store := syncthingOn(t, "linuxserver/syncthing:2.2.0")
	runs(t, app, "linuxserver/syncthing:2.1.7")

	offered, reason, err := NewAppStoreManagement().IsUpdateAvailableWith(app, store)
	assert.NilError(t, err)
	assert.Assert(t, offered, reason)

	assert.NilError(t, saveGitApp(&gitApp{App: app.Name, Origin: gitOriginCreated, Dir: t.TempDir()}))
	offered, reason, err = NewAppStoreManagement().IsUpdateAvailableWith(app, store)
	assert.NilError(t, err)
	assert.Assert(t, !offered)
	assert.Equal(t, reason, "service syncthing: the update would install linuxserver/syncthing:1.29.0, behind the linuxserver/syncthing:2.1.7 its container runs")
}

// Both checks read what runs, also when the registry does not answer: the one of every app,
// behind the badge, and the one of the update button. These apps are in no store.
func TestTheChecksSeeAContainerAheadOfItsComposeFile(t *testing.T) {
	updateChecksOffFiles(t)
	MyService = &store{appStoreManagement: NewAppStoreManagement(), compose: NewComposeService()}

	// nothing listens on port 1: the registry fails at once, without the network
	appsInDockerFrom(t,
		map[string]string{"ahead": "image: localhost:1/acme/app:1.0", "level": "image: localhost:1/acme/app:1.0"},
		map[string]string{"ahead": "localhost:1/acme/app:2.0", "level": "localhost:1/acme/app:1.0"})
	before := []byte(`{"registry":{"ahead":true,"level":true},"offered":{"ahead":true,"level":true}}`)
	assert.NilError(t, os.WriteFile(imageUpdateStatePath, before, 0o600))
	LoadImageUpdates()

	_, err := CheckImageUpdates(context.Background())
	assert.NilError(t, err)
	assert.Assert(t, !*ImageUpdateAvailable("ahead"), "the badge offers a version behind the one running")
	assert.Assert(t, *ImageUpdateAvailable("level"))

	// after a restart the badge is asked again before any check
	imageUpdates.Lock()
	imageUpdates.running = map[string]map[string][]string{}
	imageUpdates.Unlock()
	LoadImageUpdates()
	assert.DeepEqual(t, runningReferences("ahead", "app"), []string{"localhost:1/acme/app:2.0"})

	// the button, with nothing remembered
	forgetImageUpdates("ahead")
	assert.Equal(t, len(runningReferences("ahead", "app")), 0)
	apps, err := MyService.Compose().List(context.Background())
	assert.NilError(t, err)
	// an answer from before the check, which is kept for an hour, does not outlive it
	MyService.AppStoreManagement().ForgetUpgradable("ahead")
	_, reason := MyService.AppStoreManagement().UpdateAvailability(apps["ahead"])
	assert.Equal(t, reason, "")
	assert.ErrorContains(t, CheckImageUpdatesForApp(context.Background(), apps["ahead"]), "registry")
	offered, reason := MyService.AppStoreManagement().UpdateAvailability(apps["ahead"])
	assert.Assert(t, !offered)
	assert.Equal(t, reason, "service app: the update would install localhost:1/acme/app:1.0, behind the localhost:1/acme/app:2.0 its container runs")

	// a badge set before the container moved goes with the button's own check, registry or not,
	// also for the next start; an app nobody has checked gets no answer from a failed check
	assert.Assert(t, ImageUpdateAvailable("ahead") == nil)
	rememberOffered(map[string]bool{"ahead": true})
	assert.ErrorContains(t, CheckImageUpdatesForApp(context.Background(), apps["ahead"]), "registry")
	assert.Assert(t, !*ImageUpdateAvailable("ahead"), "the badge still offers what the button refuses")
	LoadImageUpdates()
	assert.Assert(t, !*ImageUpdateAvailable("ahead"))
	assert.ErrorContains(t, CheckImageUpdatesForApp(context.Background(), apps["level"]), "registry")
	assert.Assert(t, *ImageUpdateAvailable("level"), "an unreachable registry alone changes nothing")

	// a save of the settings recreates the container from the file: nothing is ahead any more
	settleImageUpdates(apps["ahead"])
	assert.Equal(t, len(runningReferences("ahead", "app")), 0)

	// an app that is gone leaves nothing for the next one of its name
	rememberRunning("gone", map[string][]string{"app": {"localhost:1/acme/app:2.0"}})
	_, err = CheckImageUpdates(context.Background())
	assert.NilError(t, err)
	assert.Equal(t, len(runningReferences("gone", "app")), 0)
}
