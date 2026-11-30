package service

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"gotest.tools/v3/assert"
)

func updateChecksOffFiles(t *testing.T) {
	t.Helper()
	logger.LogInitConsoleOnly()

	wasList, wasState, wasService := UpdateChecksOffPath, imageUpdateStatePath, MyService
	UpdateChecksOffPath = filepath.Join(t.TempDir(), "update-checks-off.json")
	imageUpdateStatePath = filepath.Join(t.TempDir(), "image_updates.json")
	MyService = &store{appStoreManagement: NewAppStoreManagement()}

	imageUpdates.Lock()
	wasRegistry, wasOffered := imageUpdates.registry, imageUpdates.offered
	imageUpdates.registry, imageUpdates.offered = map[string]bool{}, map[string]bool{}
	imageUpdates.Unlock()

	t.Cleanup(func() {
		UpdateChecksOffPath, imageUpdateStatePath, MyService = wasList, wasState, wasService
		imageUpdates.Lock()
		imageUpdates.registry, imageUpdates.offered = wasRegistry, wasOffered
		imageUpdates.Unlock()
	})
}

// CasaOS#171: an app whose checks are off is offered nothing, with the reason the
// buttons show, even when its registry moved.
func TestAnAppWhoseUpdateChecksAreOffIsOfferedNothing(t *testing.T) {
	updateChecksOffFiles(t)
	imageUpdates.Lock()
	imageUpdates.registry["gluetun-stack"] = true
	imageUpdates.Unlock()

	app := &ComposeApp{Name: "gluetun-stack", Services: types.Services{"gluetun": types.ServiceConfig{Name: "gluetun"}}}
	management := MyService.AppStoreManagement()
	assert.Assert(t, management.IsUpdateAvailable(app), "checked, the moved image is on offer")

	assert.NilError(t, SetUpdateChecks("gluetun-stack", true))
	assert.Assert(t, UpdateChecksOff.Has("gluetun-stack"))
	available, reason := management.UpdateAvailability(app)
	assert.Assert(t, !available)
	assert.Equal(t, reason, UpdateChecksOffReason)
	// the badge goes at once, without waiting for the next check
	offered := ImageUpdateAvailable("gluetun-stack")
	assert.Assert(t, offered != nil && !*offered)
	// and the app's own button asks no registry
	assert.NilError(t, CheckImageUpdatesForApp(context.Background(), app))

	assert.NilError(t, SetUpdateChecks("gluetun-stack", false))
	assert.Assert(t, !UpdateChecksOff.Has("gluetun-stack"))
	assert.Assert(t, ImageUpdateAvailable("gluetun-stack") == nil, "on again, unknown until the next check")
	// neither the cached no nor the registry's answer from before is kept: the next check says
	available, reason = management.UpdateAvailability(app)
	assert.Assert(t, !available && reason == "", "%v %q", available, reason)
}

// The list is its own file, beside the dashboard's: one does not change the other.
func TestUpdateChecksOffIsItsOwnList(t *testing.T) {
	updateChecksOffFiles(t)
	dashboardHiddenFile(t)

	assert.NilError(t, UpdateChecksOff.Set("adguard", true))
	assert.DeepEqual(t, UpdateChecksOff.List(), []string{"adguard"})
	assert.DeepEqual(t, DashboardHidden.List(), []string{})
}
