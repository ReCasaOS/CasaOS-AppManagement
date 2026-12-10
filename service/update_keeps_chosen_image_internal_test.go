package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"gotest.tools/v3/assert"
)

// CasaOS#292, the second report: a real Big Bear store app whose owner set its service
// to an image of their own. The catalogue's image comes from another repository, and an
// update wrote it over the owner's choice -- an older Home Assistant, in the report.
const bigBearHomeAssistant = "name: big-bear-home-assistant\nservices:\n  app:\n    image: %s\n" +
	"x-casaos:\n  main: app\n  store_app_id: big-bear-home-assistant\n  author: BigBearTechWorld\n  category: Home\n"

func bigBearApp(t *testing.T, image string) *ComposeApp {
	t.Helper()

	dir := t.TempDir()
	composeFile := filepath.Join(dir, common.ComposeYAMLFileName)
	assert.NilError(t, os.WriteFile(composeFile, []byte(strings.Replace(bigBearHomeAssistant, "%s", image, 1)), 0o600))

	app, err := LoadComposeAppFromConfigFile("big-bear-home-assistant", composeFile)
	assert.NilError(t, err)

	return app
}

func bigBearStore(t *testing.T, image string) *ComposeApp {
	t.Helper()

	store, err := NewComposeAppFromYAML([]byte(strings.Replace(bigBearHomeAssistant, "%s", image, 1)), true, true)
	assert.NilError(t, err)

	return store
}

func ownImageMoved(t *testing.T, moved bool) {
	t.Helper()

	imageUpdates.Lock()
	imageUpdates.registry = map[string]bool{"big-bear-home-assistant": moved}
	imageUpdates.Unlock()

	t.Cleanup(func() {
		imageUpdates.Lock()
		imageUpdates.registry = map[string]bool{}
		imageUpdates.Unlock()
	})
}

func TestAnUpdateKeepsAnImageFromAnotherRepository(t *testing.T) {
	logger.LogInitConsoleOnly()
	ownImageMoved(t, false)

	cases := []struct{ name, local, store string }{
		// his image, against a catalogue behind it (the Big Bear entry), level with it,
		// and ahead of it
		{"his own build and an older catalogue", "local/home-assistant:2026.12.0-pyelftools033", "ghcr.io/home-assistant/home-assistant:2023.12.4"},
		{"his own build and the release", "local/home-assistant:2026.12.0-pyelftools033", "ghcr.io/home-assistant/home-assistant:2026.12.0"},
		{"his own build and a newer catalogue", "local/home-assistant:2026.12.0-pyelftools033", "ghcr.io/home-assistant/home-assistant:2026.12.1"},
		// "the same happened with a standard image": Docker Hub's copy, not the catalogue's ghcr
		{"a standard image from another registry", "homeassistant/home-assistant:2026.11.3", "ghcr.io/home-assistant/home-assistant:2026.12.1"},
		{"the same tag in another repository", "homeassistant/home-assistant:2026.12.1", "ghcr.io/home-assistant/home-assistant:2026.12.1"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			local, store := bigBearApp(t, c.local), bigBearStore(t, c.store)

			offered, reason, err := NewAppStoreManagement().IsUpdateAvailableWith(local, store)
			assert.NilError(t, err)
			assert.Assert(t, !offered, "the catalogue's image would replace the one the owner chose")
			assert.Assert(t, strings.Contains(reason, "service app") && strings.Contains(reason, "another repository"), reason)

			out, err := local.updatedComposeYAML(store)
			assert.NilError(t, err)
			assert.Assert(t, strings.Contains(string(out), "image: "+c.local), "a forced update keeps the owner's image\n%s", out)

			assert.Equal(t, targetImages(local, nil, store)["app"], c.local, "the night run plans the owner's image")
		})
	}
}

// What the owner's image can still get: a newer build under its own tag, from its own
// registry. The update pulls it and the file keeps the image.
func TestAnImageFromAnotherRepositoryStillFollowsItsOwnRegistry(t *testing.T) {
	logger.LogInitConsoleOnly()
	ownImageMoved(t, true)

	local := bigBearApp(t, "homeassistant/home-assistant:2026.11.3")
	store := bigBearStore(t, "ghcr.io/home-assistant/home-assistant:2026.12.1")

	offered, reason, err := NewAppStoreManagement().IsUpdateAvailableWith(local, store)
	assert.NilError(t, err)
	assert.Assert(t, offered, reason)

	out, err := local.updatedComposeYAML(store)
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(string(out), "image: homeassistant/home-assistant:2026.11.3"), string(out))
}

// A store app on the catalogue's own repository updates as it always did, however the
// name of a Docker Hub image is written.
func TestAStoreAppOnTheCataloguesRepositoryStillUpdates(t *testing.T) {
	logger.LogInitConsoleOnly()
	ownImageMoved(t, false)

	for _, c := range []struct{ local, store string }{
		{"ghcr.io/home-assistant/home-assistant:2026.11.3", "ghcr.io/home-assistant/home-assistant:2026.12.1"},
		{"homeassistant/home-assistant:2026.11.3", "docker.io/homeassistant/home-assistant:2026.12.1"},
	} {
		local, store := bigBearApp(t, c.local), bigBearStore(t, c.store)

		offered, reason, err := NewAppStoreManagement().IsUpdateAvailableWith(local, store)
		assert.NilError(t, err)
		assert.Assert(t, offered, "%s -> %s: %s", c.local, c.store, reason)

		out, err := local.updatedComposeYAML(store)
		assert.NilError(t, err)
		assert.Assert(t, strings.Contains(string(out), "image: "+c.store), string(out))
	}

	// and an older catalogue in the same repository is still refused as a downgrade
	local := bigBearApp(t, "ghcr.io/home-assistant/home-assistant:2026.11.3")
	offered, reason, err := NewAppStoreManagement().IsUpdateAvailableWith(local, bigBearStore(t, "ghcr.io/home-assistant/home-assistant:2023.12.4"))
	assert.NilError(t, err)
	assert.Assert(t, !offered)
	assert.Assert(t, strings.Contains(reason, "behind"), reason)
}
