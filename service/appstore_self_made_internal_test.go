package service

import (
	"context"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"gotest.tools/v3/assert"
)

// homeAssistantStore is the catalogue's Home Assistant, as the ReCasaOS catalogue held
// it on 2026-12-10.
type homeAssistantStore struct{ fixtureAppStore }

func (homeAssistantStore) ComposeApp(id string) (*ComposeApp, error) {
	if id != "homeassistant" {
		return nil, nil
	}

	return NewComposeAppFromYAML([]byte("name: homeassistant\nservices:\n  homeassistant:\n    image: homeassistant/home-assistant:2026.5.4\n"+
		"x-casaos:\n  main: homeassistant\n  author: ZimaOS Team\n  category: Home\n"), true, true)
}

// homeAssistant is an installed Home Assistant running image. category is `self` for one
// made in the dashboard's form, which writes `author: self` and `category: self`; Install
// then stamps the app's name as its store_app_id, as it does for one from the store.
func homeAssistant(t *testing.T, image, author, category string) *ComposeApp {
	t.Helper()

	app, err := NewComposeAppFromYAML([]byte("name: homeassistant\nservices:\n  homeassistant:\n    image: "+image+"\n"+
		"x-casaos:\n  main: homeassistant\n  author: "+author+"\n  category: "+category+"\n  store_app_id: homeassistant\n"), true, true)
	assert.NilError(t, err)

	return app
}

// CasaOS#292: Home Assistant set up from its own image in the dashboard's form, and
// called `homeassistant`, was compared with the catalogue's Home Assistant, an entry it
// never came from, because its store_app_id is only its name. It must be decided by its
// own images, as any app from no store is.
func TestAnAppMadeInTheDashboardTakesNothingFromTheCatalogueEntryOfItsName(t *testing.T) {
	withUpdateService(t)
	MyService.AppStoreManagement().defaultAppStore = homeAssistantStore{}
	stores := config.ServerInfo.AppStoreList
	config.ServerInfo.AppStoreList = nil
	t.Cleanup(func() { config.ServerInfo.AppStoreList = stores })

	registryMoved(t, false)
	management := MyService.AppStoreManagement()

	// ahead of the catalogue: it used to be refused, the button naming the catalogue's
	// older image
	ahead := homeAssistant(t, "ghcr.io/home-assistant/home-assistant:2026.12.1", "self", "self")
	available, reason, err := management.isUpdateAvailable(ahead)
	assert.NilError(t, err)
	assert.Assert(t, !available)
	assert.Equal(t, reason, "", "an app from no store has no catalogue version to be held back by")

	// behind it: it used to be offered, and the update wrote the catalogue's image, from
	// another repository, over its own
	behind := homeAssistant(t, "ghcr.io/home-assistant/home-assistant:2026.4.1", "self", "self")
	available, _, err = management.isUpdateAvailable(behind)
	assert.NilError(t, err)
	assert.Assert(t, !available, "its registry said nothing moved, and the catalogue is not where it came from")

	store, err := behind.storeComposeAppForUpdate()
	assert.NilError(t, err)
	assert.Assert(t, store == nil, "an update of it re-pulls its own tags")

	plan := PlanUpdateAll(context.Background(), map[string]*ComposeApp{"homeassistant": behind},
		func(*ComposeApp) bool { return true }, management.ComposeApp, false)
	assert.Equal(t, len(plan), 1)
	assert.Equal(t, plan[0].Kind, codegen.Image)
	assert.Equal(t, plan[0].Services[0].To, "ghcr.io/home-assistant/home-assistant:2026.4.1")

	// its own registry still decides, whatever case the form wrote
	registryMoved(t, true)
	available, _, err = management.isUpdateAvailable(homeAssistant(t, "ghcr.io/home-assistant/home-assistant:2026.4.1", "Self", "Self"))
	assert.NilError(t, err)
	assert.Assert(t, available)
}

// The same app installed from the store keeps its catalogue, and is still never offered
// a catalogue behind it. A store app can say `author: self` (four entries did on
// 2026-12-10), or get `category: self` from the form when its entry has none and its
// settings are saved: one of the two is not enough.
func TestAStoreAppStillFollowsItsCatalogue(t *testing.T) {
	withUpdateService(t)
	MyService.AppStoreManagement().defaultAppStore = homeAssistantStore{}
	stores := config.ServerInfo.AppStoreList
	config.ServerInfo.AppStoreList = nil
	t.Cleanup(func() { config.ServerInfo.AppStoreList = stores })

	registryMoved(t, true)
	management := MyService.AppStoreManagement()

	ahead := homeAssistant(t, "homeassistant/home-assistant:2026.12.1", "self", "Home")
	available, reason, err := management.isUpdateAvailable(ahead)
	assert.NilError(t, err)
	assert.Assert(t, !available)
	assert.Assert(t, strings.Contains(reason, "behind"), reason)

	behind := homeAssistant(t, "homeassistant/home-assistant:2026.4.1", "ZimaOS Team", "self")
	available, _, err = management.isUpdateAvailable(behind)
	assert.NilError(t, err)
	assert.Assert(t, available)

	store, err := behind.storeComposeAppForUpdate()
	assert.NilError(t, err)
	assert.Assert(t, store != nil)
	assert.Equal(t, store.Services["homeassistant"].Image, "homeassistant/home-assistant:2026.5.4")
}

// An app decided by its registry alone, now including one made in the dashboard, is
// still never offered an image whose digest comparison is known to be wrong.
func TestTheBlacklistHoldsWithoutACatalogueEntry(t *testing.T) {
	imageUpdates.Lock()
	imageUpdates.registry = map[string]bool{"sd": true}
	imageUpdates.Unlock()
	t.Cleanup(func() {
		imageUpdates.Lock()
		imageUpdates.registry = map[string]bool{}
		imageUpdates.Unlock()
	})

	app, err := NewComposeAppFromYAML([]byte("name: sd\nservices:\n  sd:\n    image: "+NoUpdateBlacklist[0]+"\n"+
		"x-casaos:\n  main: sd\n  author: self\n  category: self\n  store_app_id: sd\n"), true, true)
	assert.NilError(t, err)

	available, reason, err := (&AppStoreManagement{}).isUpdateAvailable(app)
	assert.NilError(t, err)
	assert.Assert(t, !available)
	assert.Assert(t, strings.Contains(reason, "cannot be compared"), reason)
}

// registryMoved sets what the registry said about homeassistant, until the test ends.
func registryMoved(t *testing.T, moved bool) {
	t.Helper()

	imageUpdates.Lock()
	imageUpdates.registry = map[string]bool{"homeassistant": moved}
	imageUpdates.Unlock()

	t.Cleanup(func() {
		imageUpdates.Lock()
		imageUpdates.registry = map[string]bool{}
		imageUpdates.Unlock()
	})
}
