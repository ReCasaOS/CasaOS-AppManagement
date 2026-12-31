package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/samber/lo"
	"gotest.tools/v3/assert"
)

// enough lookups for a random pick among the stores to show
const lookups = 100

const syncthingEntry = "name: syncthing\nservices:\n  syncthing:\n    image: %s\n" +
	"x-casaos:\n  main: syncthing\n  store_app_id: syncthing\n  author: ZimaOS Team\n  category: Productivity\n"

func syncthingFrom(t *testing.T, image string) *ComposeApp {
	t.Helper()

	app, err := NewComposeAppFromYAML([]byte(strings.Replace(syncthingEntry, "%s", image, 1)), true, true)
	assert.NilError(t, err)

	return app
}

// installedSyncthing is Syncthing as List serves it, from a compose file and an optional .env.
func installedSyncthing(t *testing.T, image, dotEnv string) *ComposeApp {
	t.Helper()

	dir := t.TempDir()
	composeFile := filepath.Join(dir, common.ComposeYAMLFileName)
	assert.NilError(t, os.WriteFile(composeFile, []byte(strings.Replace(syncthingEntry, "%s", image, 1)), 0o600))
	if dotEnv != "" {
		assert.NilError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(dotEnv), 0o600))
	}
	app, err := LoadComposeAppFromConfigFile("syncthing", composeFile)
	assert.NilError(t, err)

	return app
}

// registeredStores registers one store per image, in that order, each holding Syncthing on it
// and a category and a recommendation of its own.
func registeredStores(t *testing.T, images ...string) {
	t.Helper()
	withUpdateService(t)

	was := config.ServerInfo.AppStoreList
	config.ServerInfo.AppStoreList = nil
	t.Cleanup(func() { config.ServerInfo.AppStoreList = was })

	for i, image := range images {
		url := "https://store-" + string(rune('a'+i)) + ".test/main.zip"
		appStoreMap[url] = &appStore{
			url:         url,
			catalog:     map[string]*ComposeApp{"syncthing": syncthingFrom(t, image)},
			categoryMap: map[string]codegen.CategoryInfo{"Productivity": {Font: lo.ToPtr(image)}},
			recommend:   []string{image},
		}
		t.Cleanup(func() { delete(appStoreMap, url) })
		config.ServerInfo.AppStoreList = append(config.ServerInfo.AppStoreList, url)
	}
}

// CasaOS#427, CasaOS#430: the stores were walked in the random order of a map, so two
// lookups of one id could answer with two stores.
func TestTheFirstRegisteredStoreAnswersForAnAppInSeveral(t *testing.T) {
	logger.LogInitConsoleOnly()
	images := []string{"linuxserver/syncthing:2.1.7", "linuxserver/syncthing:1.29.0", "linuxserver/syncthing:1.30.0"}
	registeredStores(t, images...)
	management := MyService.AppStoreManagement()

	for range lookups {
		app, err := management.ComposeApp("syncthing")
		assert.NilError(t, err)
		assert.Equal(t, app.Services["syncthing"].Image, images[0])

		catalog, err := management.Catalog()
		assert.NilError(t, err)
		assert.Assert(t, catalog["syncthing"] == app, "the list shows the entry a lookup answers with")

		categories, err := management.CategoryMap()
		assert.NilError(t, err)
		assert.Equal(t, *categories["Productivity"].Font, images[0])

		recommend, err := management.Recommend()
		assert.NilError(t, err)
		assert.DeepEqual(t, recommend, images)
	}
}

// CasaOS#427: the check passed on one store and the write took another, so Syncthing 2.1.7
// became 1.29.0. Whichever store comes first, the older tag is never written.
func TestAnUpdateNeverWritesTheOlderTagOfAnotherStore(t *testing.T) {
	logger.LogInitConsoleOnly()
	const older, newer = "linuxserver/syncthing:1.29.0", "linuxserver/syncthing:2.1.8"

	for _, c := range []struct {
		name    string
		stores  []string
		offered bool
	}{
		{"the newer store first", []string{newer, older}, true},
		{"the older store first", []string{older, newer}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			registeredStores(t, c.stores...)
			app := installedSyncthing(t, "linuxserver/syncthing:2.1.7", "")

			for range lookups {
				offered, reason, err := MyService.AppStoreManagement().isUpdateAvailable(app)
				assert.NilError(t, err)
				assert.Equal(t, offered, c.offered, reason)

				// also when the check was skipped
				out, _, err := app.prepareUpdate(common.WithProperties(t.Context(), map[string]string{}))
				assert.Assert(t, !strings.Contains(string(out), older), string(out))
				if c.offered {
					assert.NilError(t, err)
					assert.Assert(t, strings.Contains(string(out), "image: "+newer), string(out))
				} else {
					assert.ErrorContains(t, err, reason)
				}
			}
		})
	}
}

// The write compares what the check compares, the images with the .env applied: a tag kept
// in the .env must not make an update on offer fail.
func TestTheWriteReadsATagFromTheDotEnvAsTheCheckDoes(t *testing.T) {
	logger.LogInitConsoleOnly()
	const image, store = "linuxserver/syncthing:${TAG}", "linuxserver/syncthing:1.29.0"

	for _, c := range []struct{ tag, written, refused string }{
		{"1.28.0", store, ""},
		{"2.1.7", "", "behind"},
		{"latest", image, ""}, // a stream is re-pulled, and the file keeps it
	} {
		t.Run(c.tag, func(t *testing.T) {
			app := installedSyncthing(t, image, "TAG="+c.tag+"\n")

			out, err := app.updatedComposeYAML(syncthingFrom(t, store))
			if c.refused != "" {
				assert.ErrorContains(t, err, c.refused)
				return
			}
			assert.NilError(t, err)
			assert.Assert(t, strings.Contains(string(out), "image: "+c.written), string(out))

			tag, err := app.UpdateTargetTag(syncthingFrom(t, store))
			assert.NilError(t, err)
			assert.Equal(t, tag, lo.Ternary(c.written == store, "1.29.0", c.tag), "the version announced is the one written")
		})
	}
}

// A service behind an inactive profile does not run, but the write reads it: its tag is the
// one of the .env too.
func TestTheWriteReadsTheTagOfAnInactiveServiceFromTheDotEnv(t *testing.T) {
	logger.LogInitConsoleOnly()
	dir := t.TempDir()
	composeFile := filepath.Join(dir, common.ComposeYAMLFileName)
	assert.NilError(t, os.WriteFile(composeFile, []byte("name: web\nservices:\n  app:\n    image: acme/app:1\n"+
		"  cache:\n    image: acme/cache:${TAG}\n    profiles: [extra]\n"), 0o600))
	assert.NilError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("TAG=6\n"), 0o600))
	app, err := LoadComposeAppFromConfigFile("web", composeFile)
	assert.NilError(t, err)

	update := func(cache string) ([]byte, error) {
		store, err := NewComposeAppFromYAML([]byte("name: web\nservices:\n  app:\n    image: acme/app:2\n  cache:\n    image: "+cache+"\n"), true, true)
		assert.NilError(t, err)
		return app.updatedComposeYAML(store)
	}

	out, err := update("acme/cache:7")
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(string(out), "image: acme/cache:7"), string(out))
	_, err = update("acme/cache:5")
	assert.ErrorContains(t, err, "behind the acme/cache:6")
}
