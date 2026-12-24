package service

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/moby/moby/api/types/container"
	"go.uber.org/zap"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
)

// Apps stopped along with the one being copied (ReCasaOS/CasaOS#365).
//
// A backup holds one app still at a time, so whatever the order, the apps that use a Redis
// run while that Redis is down for its copy, and fill their logs with connection errors. The
// owner says which apps those are, once for the box. They are stopped before the app they
// use and started after it, for its copy only.

var (
	ErrInvalidBackupStopWith = errors.New("invalid linked apps")
	BackupStopWithPath       = "/var/lib/casaos/backups/stop-with.json"

	backupStopWithLock sync.Mutex
)

// linkedBackupKind is what holds an app stopped for another's copy. Not "backup": the
// interface and a fleet's master would say the app is being backed up.
const linkedBackupKind = "linked-backup"

// linkedBusyReason is why an app stopped for another's copy refuses anything else.
const linkedBusyReason = "it is stopped while an app it is linked to is backed up, and starts again when that copy ends or is stopped"

const (
	maxLinkedApps    = 500
	maxLinkedAppName = 255
)

// Variables so a test does not wait.
var (
	// linkedPatience is how long the apps stopped with another wait for it to be ready again
	linkedPatience = time.Minute
	// linkedSettle is what an app with no health check is given once it runs: nothing says when
	// it answers
	linkedSettle = 3 * time.Second
	linkedPoll   = time.Second
)

// BackupStopWith is, by app, the apps stopped along with it. A missing file is no link.
func BackupStopWith() (map[string][]string, error) {
	backupStopWithLock.Lock()
	defer backupStopWithLock.Unlock()

	return readStopWith()
}

func readStopWith() (map[string][]string, error) {
	content, err := os.ReadFile(BackupStopWithPath)
	if os.IsNotExist(err) {
		return map[string][]string{}, nil
	}
	if err != nil {
		return nil, err
	}

	var links map[string][]string
	if err := stdjson.Unmarshal(content, &links); err != nil {
		return nil, fmt.Errorf("%s cannot be read; delete it to choose the linked apps again: %w", BackupStopWithPath, err)
	}

	// a file edited by hand is held to what PUT refuses
	return cleanStopWith(links)
}

// SetBackupStopWith replaces the links with what the owner chose.
func SetBackupStopWith(links map[string][]string) error {
	clean, err := cleanStopWith(links)
	if err != nil {
		return err
	}

	backupStopWithLock.Lock()
	defer backupStopWithLock.Unlock()

	return writeStopWith(clean)
}

func writeStopWith(links map[string][]string) error {
	encoded, err := stdjson.MarshalIndent(links, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(BackupStopWithPath), 0o700); err != nil {
		return err
	}
	// synced before it takes the name, as the exclusions are
	temp, err := os.OpenFile(BackupStopWithPath+".tmp", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := temp.Write(encoded); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}

	return os.Rename(temp.Name(), BackupStopWithPath)
}

// cleanStopWith is the links as they are kept: each app once, sorted, an app with none left
// out. An app that is not installed is kept: it may be back tomorrow, and is ignored until then.
func cleanStopWith(links map[string][]string) (map[string][]string, error) {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidBackupStopWith, fmt.Sprintf(format, args...))
	}
	named := func(app string) error {
		switch {
		case app == "" || len(app) > maxLinkedAppName || app != strings.TrimSpace(app) || strings.IndexFunc(app, unicode.IsControl) >= 0:
			return refuse("%q is not the name of an app", app)
		case app == SystemBackupName:
			return refuse("the backup of the box stops services, not apps")
		case app == FilesBackupName:
			return refuse("the backup of the chosen files stops nothing")
		}

		return nil
	}

	if len(links) > maxLinkedApps {
		return nil, refuse("at most %d apps", maxLinkedApps)
	}

	clean := map[string][]string{}
	for app, others := range links {
		if err := named(app); err != nil {
			return nil, err
		}
		if len(others) > maxLinkedApps {
			return nil, refuse("at most %d apps stopped with `%s`", maxLinkedApps, app)
		}
		for _, other := range others {
			if err := named(other); err != nil {
				return nil, err
			}
			if other == app {
				return nil, refuse("`%s` is stopped for its own copy already", app)
			}
		}
		if len(others) > 0 {
			clean[app] = slices.Compact(slices.Sorted(slices.Values(others)))
		}
	}

	return clean, nil
}

// forgetBackupStopWith removes app from the links, on both sides: what an uninstall does.
func forgetBackupStopWith(app string) error {
	backupStopWithLock.Lock()
	defer backupStopWithLock.Unlock()

	links, err := readStopWith()
	if err != nil {
		return err
	}

	kept := map[string][]string{}
	for name, others := range links {
		others = slices.DeleteFunc(slices.Clone(others), func(other string) bool { return other == app })
		if name != app && len(others) > 0 {
			kept[name] = others
		}
	}
	if maps.EqualFunc(kept, links, slices.Equal) {
		return nil
	}

	return writeStopWith(kept)
}

// linkedApp is an installed app to stop with another, as holdLinked needs it.
type linkedApp struct {
	name       string
	dns        bool
	containers func(context.Context) (map[string][]codegen.ContainerSummary, error)
}

// installedLinkedApps are those of names that are installed, in the order of names.
func installedLinkedApps(ctx context.Context, names []string) ([]linkedApp, error) {
	composeApps, err := MyService.Compose().List(ctx)
	if err != nil {
		return nil, err
	}

	apps := []linkedApp{}
	for _, name := range names {
		if app := composeApps[name]; app != nil {
			apps = append(apps, linkedApp{name: name, dns: servesDNS(app.Services), containers: func(ctx context.Context) (map[string][]codegen.ContainerSummary, error) {
				return app.Containers(ctx)
			}})
		}
	}

	return apps, nil
}

// linkedHold is the apps stopped with another, in the order they were stopped.
type linkedHold struct {
	releases []func()
	// stopped went down with the app; notStopped were to, and something kept them up
	stopped, notStopped []string
}

// holdLinked stops the apps linked to app that run, and never fails: the backup matters more
// than errors in a log, so an app that cannot be stopped is left as it is and said so.
//
// Each is claimed without waiting. This runs with app claimed already, and two backups that
// waited for each other's app would wait for ever.
func holdLinked(ctx context.Context, docker containerStopStarter, app string, lookup func(context.Context, []string) ([]linkedApp, error)) *linkedHold {
	hold := &linkedHold{}

	links, err := BackupStopWith()
	if err != nil {
		logger.Error("the linked apps cannot be read, so none is stopped for this copy", zap.Error(err), zap.String("app", app))

		return hold
	}
	if len(links[app]) == 0 {
		return hold
	}

	if lookup == nil {
		lookup = installedLinkedApps
	}
	others, err := lookup(ctx, links[app])
	if err != nil {
		logger.Error("the linked apps cannot be listed, so none is stopped for this copy", zap.Error(err), zap.String("app", app))
		hold.notStopped = links[app]

		return hold
	}

	for _, other := range others {
		// what is left is not stopped, and holdApp refuses the app itself next
		if ctx.Err() != nil {
			break
		}

		release, running, err := holdOneLinked(ctx, docker, app, other)
		switch {
		case err != nil:
			logger.Error("a linked app was not stopped for this copy", zap.Error(err), zap.String("app", app), zap.String("linked", other.name))
			hold.notStopped = append(hold.notStopped, other.name)
		case running:
			hold.releases = append(hold.releases, release)
			hold.stopped = append(hold.stopped, other.name)
		}
	}

	return hold
}

// holdOneLinked claims and stops one app linked to app. running is false, with nothing held, for an
// app that is off already. After an error nothing is held either.
func holdOneLinked(ctx context.Context, docker containerStopStarter, app string, other linkedApp) (release func(), running bool, err error) {
	if other.dns {
		return nil, false, errors.New("it answers DNS")
	}

	end, err := beginLinked(other.name, app)
	if err != nil {
		return nil, false, err
	}

	containerLists, err := other.containers(ctx)
	if err != nil || len(runningContainerIDs(containerLists)) == 0 {
		end()

		return nil, false, err
	}

	start, err := holdApp(ctx, docker, other.name, containerLists)
	release = func() {
		defer end()
		if err := start(); err != nil {
			logger.Error("a linked app did not come back after the copy", zap.Error(err), zap.String("app", other.name))
		}
	}
	if err != nil {
		release()

		return nil, false, err
	}

	return release, true, nil
}

// release starts the apps back, the last stopped first.
func (h *linkedHold) release() {
	for _, release := range slices.Backward(h.releases) {
		release()
	}
	h.releases = nil
}

// waitReady waits until the containers ids run again and are not said to be anything but
// healthy, linkedPatience at most. It goes on when ctx is cancelled: a backup stopped from the
// interface brings its apps back the same way.
func waitReady(ctx context.Context, app string, ids []string, list func(context.Context) (map[string][]codegen.ContainerSummary, error)) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), linkedPatience)
	defer cancel()

	for {
		containerLists, err := list(ctx)
		if err == nil {
			if ready, checked := containersReady(containerLists, ids); ready {
				if !checked {
					time.Sleep(linkedSettle)
				}

				return
			}
		}

		select {
		case <-ctx.Done():
			logger.Warn("the app is not ready yet after its copy; the apps linked to it are started all the same", zap.String("app", app), zap.Error(err))

			return
		case <-time.After(linkedPoll):
		}
	}
}

// containersReady says whether each of ids runs and is healthy, or ended as it should; checked
// is whether every one that runs has a health check to say so.
func containersReady(containerLists map[string][]codegen.ContainerSummary, ids []string) (ready, checked bool) {
	found, checked := 0, true
	for _, list := range containerLists {
		for _, c := range list {
			if !slices.Contains(ids, c.ID) {
				continue
			}
			found++
			switch {
			case c.State == container.StateExited && c.ExitCode == 0:
			case c.State != container.StateRunning:
				return false, false
			case c.Health == "" || c.Health == container.NoHealthcheck:
				checked = false
			case c.Health != container.Healthy:
				return false, false
			}
		}
	}

	return found == len(ids), checked
}

// beginLinked claims app for as long as it is stopped for the copy of main. Unlike Begin it
// refuses an app that is only marked too: a backup copying it live, or one the scheduler is
// about to run, which would otherwise wait for the whole of another's copy.
func beginLinked(app, main string) (end func(), err error) {
	appOperations.Lock()
	defer appOperations.Unlock()

	if kinds := appOperations.marked[app]; len(kinds) > 0 {
		return nil, ErrAppBusy{App: app, Running: kinds[0]}
	}
	if running, ok := appOperations.running[app]; ok {
		return nil, ErrAppBusy{App: app, Running: running}
	}
	if appOperations.cleaning {
		return nil, ErrAppBusy{App: app, Running: "cleanup"}
	}
	appOperations.running[app] = linkedBackupKind
	appOperations.linkedTo[app] = main

	var once sync.Once

	return func() {
		once.Do(func() {
			appOperations.Lock()
			defer appOperations.Unlock()
			delete(appOperations.running, app)
			delete(appOperations.linkedTo, app)
		})
	}, nil
}

// StoppedForCopyOf is the app whose copy keeps app stopped, "" when none does.
func StoppedForCopyOf(app string) string {
	appOperations.Lock()
	defer appOperations.Unlock()

	return appOperations.linkedTo[app]
}

// HeldForCopy is ErrAppBusy while a backup or a restore keeps app stopped, its own or the one
// of an app it is linked to: started then, it would write under the copy.
func HeldForCopy(app string) error {
	appOperations.Lock()
	defer appOperations.Unlock()

	switch kind := appOperations.running[app]; kind {
	case "backup", "restore", linkedBackupKind:
		return ErrAppBusy{App: app, Running: kind}
	}

	return nil
}
