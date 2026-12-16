package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
)

// rebuildRestorer is what a rebuild reads a destination with.
type rebuildRestorer interface {
	BackupRestorer
	backupLister
}

// Rebuilder runs a rebuild: the box first, then each app, with the restores a click would
// run. Nothing here depends on a session: restoring the box replaces the accounts.
type Rebuilder struct {
	Restorer   rebuildRestorer
	Units      unitControl
	Docker     backupDocker
	Install    RestoreInstaller
	RcloneConf string
	// Ready asks the rclone daemon whether it answers; nil asks nothing.
	Ready func() error
	// Installed is the apps this box runs now.
	Installed func(context.Context) (map[string]*ComposeApp, error)
	// Modules runs the core's module assistant; nil installs no module.
	Modules moduleAssistant
	// VMCommand has the VM module put back the definitions in dir, and returns what it printed.
	VMCommand func(ctx context.Context, dir string) ([]byte, error)
}

// NewRebuilder is the Rebuilder of this box.
func NewRebuilder(restorer rebuildRestorer, docker backupDocker, install RestoreInstaller, installed func(context.Context) (map[string]*ComposeApp, error)) Rebuilder {
	return Rebuilder{
		Restorer: restorer, Units: Systemd(), Docker: docker, Install: install,
		RcloneConf: rcloneConfigPath, Installed: installed, Modules: SystemdModules(), VMCommand: runVMCommand,
		Ready: func() error {
			_, err := rclone.NewClient().Destinations()

			return err
		},
	}
}

// RebuildRequest is one rebuild asked for.
type RebuildRequest struct {
	Destination  string
	BoxStamp     string
	Mode         string
	Apps         []RebuildApp // name and stamp of each app to restore
	AllowMissing []string
}

// variables so a test runs on fakes, and in its own goroutine
var (
	rebuildRestoreBox = SystemRestoreOnDemand
	rebuildRestoreApp = RestoreOnDemand
	goRebuild         = func(run func()) { go run() }
)

// how long the rclone daemon is waited for after its restart, and how often it is asked
var (
	rcloneWait  = 30 * time.Second
	rclonePause = 500 * time.Millisecond
)

// rebuildRunLock guards the reading and writing back of the document.
var rebuildRunLock sync.Mutex

// ErrNoRebuild is an action on a rebuild when there is none.
var ErrNoRebuild = errors.New("there is no rebuild")

func rebuildDestinationPath() string {
	return filepath.Join(filepath.Dir(RebuildPath), "rebuild-destination.conf")
}

// updateRebuild changes the document under its lock and writes it.
func updateRebuild(change func(*Rebuild) error) (*Rebuild, error) {
	rebuildRunLock.Lock()
	defer rebuildRunLock.Unlock()

	job, err := LoadRebuild()
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, ErrNoRebuild
	}
	if err := change(job); err != nil {
		return nil, err
	}

	return job, saveRebuild(job)
}

// Start opens a rebuild and runs it in the background.
func (r Rebuilder) Start(_ context.Context, request RebuildRequest) error {
	switch {
	case request.Destination == "":
		return ErrRestoreNeedsDestination
	case request.BoxStamp == "":
		return ErrRestoreNeedsStamp
	}

	if err := r.open(request); err != nil {
		return err
	}
	goRebuild(func() { r.run(context.Background()) })

	return nil
}

// open keeps the destination and writes the document, under the lock.
func (r Rebuilder) open(request RebuildRequest) error {
	rebuildRunLock.Lock()
	defer rebuildRunLock.Unlock()

	if job, err := LoadRebuild(); job != nil || err != nil {
		return ErrRebuildOpen
	}

	// taken before anything changes: without it the destination cannot be put back
	conf, err := os.ReadFile(r.RcloneConf)
	if err != nil {
		return fmt.Errorf("rclone's configuration cannot be read: %w", err)
	}
	kept, err := keepDestination(conf, request.Destination)
	if err != nil {
		return err
	}
	if err := writeSecret(rebuildDestinationPath(), kept); err != nil {
		return err
	}

	apps := []RebuildApp{}
	for _, app := range request.Apps {
		apps = append(apps, RebuildApp{Name: app.Name, Stamp: app.Stamp, State: RebuildAppTodo, Data: app.Data})
	}
	// the oldest backup first: of two apps holding one folder, the newer backup stays
	sort.SliceStable(apps, func(i, j int) bool {
		if apps[i].Stamp != apps[j].Stamp {
			return apps[i].Stamp < apps[j].Stamp
		}

		return apps[i].Name < apps[j].Name
	})

	return saveRebuild(&Rebuild{
		Destination: request.Destination, Mode: request.Mode, BoxStamp: request.BoxStamp, Phase: RebuildPhaseBox,
		Apps: apps, AllowMissing: request.AllowMissing, StartedAt: time.Now().UTC(),
	})
}

// Resume picks a rebuild up again: the box if it did not come back, then every app that is
// neither done nor left out.
func (r Rebuilder) Resume() error {
	_, err := updateRebuild(func(job *Rebuild) error {
		switch job.Phase {
		case RebuildPhaseInterrupted, RebuildPhaseFailed, RebuildPhaseReport:
		default:
			return errors.New("the rebuild is under way")
		}
		// the destination as it is now, which the owner may have signed in to again --
		// unless the box restore was cut, which may have left the old box's in its place
		if job.BoxDone || job.Phase != RebuildPhaseInterrupted {
			r.keepAgain(job.Destination)
		}
		job.Phase = RebuildPhaseApps
		if !job.BoxDone {
			job.Phase = RebuildPhaseBox
		}
		job.Abort, job.Error = false, ""
		resumeModules(job.Modules)
		resumeVMs(job.VMs)
		var again []RebuildApp
		for i, app := range job.Apps {
			switch app.State {
			case RebuildAppRunning, RebuildAppPartial, RebuildAppFailed:
				again = append(again, app)
				job.Apps[i] = RebuildApp{Name: app.Name, Stamp: app.Stamp, State: RebuildAppTodo, Reinstall: true, Folders: app.Folders, Data: app.Data}
			}
		}
		// an app restored again puts its folders back as its backup had them: the newer
		// ones that hold one of them are restored after it, so theirs is what stays
		for i, app := range job.Apps {
			if app.State != RebuildAppDone {
				continue
			}
			for _, earlier := range again {
				if earlier.Stamp < app.Stamp && len(sharedFolders(map[string][]string{earlier.Name: earlier.Folders, app.Name: app.Folders})) > 0 {
					job.Apps[i].State = RebuildAppTodo

					break
				}
			}
		}

		return nil
	})
	if err != nil {
		return err
	}
	goRebuild(func() { r.run(context.Background()) })

	return nil
}

// AbortRebuild stops a rebuild after the step under way.
func AbortRebuild() error {
	_, err := updateRebuild(func(job *Rebuild) error {
		if job.Phase != RebuildPhaseBox && job.Phase != RebuildPhaseApps {
			return errors.New("the rebuild is not under way")
		}
		job.Abort = true

		return nil
	})

	return err
}

// RecoverAtStart says of a rebuild the last process did not finish that it was cut. A box
// restore stops services before it copies: they are started again, or nobody could sign in
// to resume. Nothing resumes by itself.
func (r Rebuilder) RecoverAtStart() {
	// a clone cut short, or whose put-back failed, left this box's files set aside: they come
	// back whatever the job says, with the services stopped meanwhile
	// the module fiches a restore cut short held aside come back too; nothing else depends on them
	if err := putKeptBackFrom(moduleKeptDir); err != nil {
		logger.Error("the module fiches of this machine could not be put back", zap.Error(err))
	}
	// so do this box's fleet files a restore cut short held aside: the backup's may name a master that is no more
	if err := putKeptBackFrom(fleetKeptDir); err != nil {
		logger.Error("this box's fleet files could not be put back", zap.Error(err))
	}
	revived := false
	if _, err := os.Stat(keptList()); err == nil {
		for _, unit := range systemUnits {
			if err := r.Units.Stop(unit); err != nil {
				logger.Error("a service did not stop to put this box's files back", zap.Error(err), zap.String("unit", unit))
			}
		}
		putErr := putKeptBack()
		// a kept list only exists for a clone: the telemetry id came from the other box
		if putErr == nil {
			if err := clearTelemetryID(path.Join(systemDataRoot, "telemetry.json")); err != nil {
				logger.Error("the telemetry id of the other box could not be cleared", zap.Error(err))
			}
		}
		startUnitsAfterPutBack(r.Units, putErr, true)
		revived = true
	}
	if _, err := LoadRebuild(); err != nil {
		// nobody can tell where it stopped: the services are started, or nobody signs in
		logger.Error("the rebuild under way cannot be read", zap.Error(err))
		if !revived {
			r.startUnits()
		}

		return
	}
	box := false
	_, err := updateRebuild(func(job *Rebuild) error {
		if job.Phase != RebuildPhaseBox && job.Phase != RebuildPhaseApps {
			return ErrNoRebuild
		}
		box = !job.BoxDone
		job.Phase = RebuildPhaseInterrupted

		return nil
	})
	if errors.Is(err, ErrNoRebuild) {
		return
	}
	if err != nil {
		logger.Error("a rebuild cut short could not be marked", zap.Error(err))
		return
	}
	if box && !revived {
		r.startUnits()
	}
}

// startUnits starts the services a box restore stops, after putting back the files of this
// box a clone set aside. If they cannot be put back, local-storage stays down: it must
// never run on the other box's database.
func (r Rebuilder) startUnits() {
	startUnitsAfterPutBack(r.Units, putKeptBack(), false)
}

// keepAgain keeps the destination as rclone's configuration has it now, when it has it.
func (r Rebuilder) keepAgain(destination string) {
	conf, err := os.ReadFile(r.RcloneConf)
	if err != nil {
		return
	}
	kept, err := keepDestination(conf, destination)
	if err != nil {
		return
	}
	if err := writeSecret(rebuildDestinationPath(), kept); err != nil {
		logger.Error("the destination in use could not be kept again", zap.Error(err))
	}
}

// putDestination writes the kept destination back into rclone's configuration and has
// rclone read it.
func (r Rebuilder) putDestination() error {
	kept, err := os.ReadFile(rebuildDestinationPath())
	if err != nil {
		return fmt.Errorf("the destination in use was not kept: %w", err)
	}
	conf, err := os.ReadFile(r.RcloneConf)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := writeSecret(r.RcloneConf, putDestinationBack(conf, kept)); err != nil {
		return err
	}

	if err := r.Units.Restart(rcloneUnit); err != nil {
		return err
	}

	return r.waitForRclone()
}

// waitForRclone waits for the daemon: systemctl returns before it listens.
func (r Rebuilder) waitForRclone() error {
	if r.Ready == nil {
		return nil
	}
	for deadline := time.Now().Add(rcloneWait); ; time.Sleep(rclonePause) {
		err := r.Ready()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("rclone did not answer after its restart: %w", err)
		}
	}
}

// writeSecret writes a file only root reads, whole or not at all: flushed before it takes
// its name, so a power cut leaves the old one or the new one.
func writeSecret(file string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	half := file + ".tmp"
	handle, err := os.OpenFile(half, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = handle.Write(content)
	if err == nil {
		err = handle.Sync()
	}
	if closeErr := handle.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}

	return os.Rename(half, file)
}

// run is the rebuild itself, from wherever the document says it is.
func (r Rebuilder) run(ctx context.Context) {
	err := r.runSteps(ctx)
	if err == nil {
		return
	}
	logger.Error("the rebuild of the box stopped", zap.Error(err))
	if _, err := updateRebuild(func(job *Rebuild) error {
		job.Phase, job.Error = RebuildPhaseFailed, err.Error()

		return nil
	}); err != nil {
		logger.Error("the rebuild could not be written down", zap.Error(err))
	}
}

func (r Rebuilder) runSteps(ctx context.Context) error {
	job, err := LoadRebuild()
	if err != nil || job == nil {
		return errors.Join(ErrNoRebuild, err)
	}

	if !job.BoxDone {
		if err := r.restoreBox(ctx, job); err != nil {
			return err
		}
		if job, err = updateRebuild(func(job *Rebuild) error {
			job.BoxDone, job.Phase = true, RebuildPhaseApps

			return nil
		}); err != nil {
			return err
		}
	} else if err := r.putDestination(); err != nil {
		return err
	}

	for i := range job.Apps {
		// read again before each: an abort is written into the document
		if job, err = LoadRebuild(); err != nil || job == nil {
			return errors.Join(ErrNoRebuild, err)
		}
		if job.Abort {
			break
		}
		if job.Apps[i].State != RebuildAppTodo {
			continue
		}
		if err := r.restoreApp(ctx, job, i); err != nil {
			return err
		}
	}

	// after the apps: the packages of a module can be slow to come
	if err := r.restoreModules(ctx); err != nil {
		return err
	}
	// after the modules: the VM module is the one that defines them
	if err := r.restoreVMs(ctx); err != nil {
		return err
	}

	_, err = updateRebuild(func(job *Rebuild) error {
		for i := range job.Apps {
			if job.Abort && job.Apps[i].State == RebuildAppTodo {
				job.Apps[i].State, job.Apps[i].Reason = RebuildAppSkipped, "aborted"
			}
		}
		folders := map[string][]string{}
		for _, app := range job.Apps {
			folders[app.Name] = app.Folders
		}
		job.Shared = sharedFolders(folders)
		job.Phase = RebuildPhaseReport

		return nil
	})

	return err
}

// restoreBox restores the box, with the destination in use in rclone's configuration both
// before -- a restore cut half way may have put another one there -- and after.
func (r Rebuilder) restoreBox(ctx context.Context, job *Rebuild) error {
	if err := r.putDestination(); err != nil {
		return err
	}
	report, err := rebuildRestoreBox(ctx, r.Restorer, r.Units, SystemRestoreOptions{Destination: job.Destination, Stamp: job.BoxStamp, Clone: job.Mode == RebuildModeClone, Rebuild: true})
	// put back after a failure too: what stays in rclone's configuration then holds the
	// destination in use, and what the owner repairs there is kept when trying again
	putErr := r.putDestination()
	// the notes of this pass replace those of the last, whether the box came back or not
	_, noteErr := updateRebuild(func(job *Rebuild) error {
		job.BoxNotes = report.Notes
		job.Modules = mergeModules(job.Modules, report.Modules)
		job.VMs = mergeVMs(job.VMs, report.VMs)

		return nil
	})
	if err != nil {
		if noteErr != nil {
			logger.Error("the notes of the box restore could not be written", zap.Error(noteErr))
		}

		return fmt.Errorf("the box did not come back: %w", err)
	}

	return errors.Join(putErr, noteErr)
}

// restoreApp restores the i-th app and writes what came of it. It returns an error only
// when the document cannot be written: an app's own failure stays the app's.
func (r Rebuilder) restoreApp(ctx context.Context, job *Rebuild, i int) error {
	app := job.Apps[i]
	set := func(state, reason string, missing []BackupOperation) error {
		_, err := updateRebuild(func(job *Rebuild) error {
			job.Apps[i].State, job.Apps[i].Reason, job.Apps[i].Missing = state, reason, missing

			return nil
		})

		return err
	}

	manifest, err := fetchManifest(ctx, r.Restorer, job.Destination, RootFor(app.Name, app.Stamp))
	if err != nil {
		return set(RebuildAppFailed, err.Error(), nil)
	}
	if _, err := updateRebuild(func(job *Rebuild) error {
		job.Apps[i].Folders = boundFolders(manifest)

		return nil
	}); err != nil {
		return err
	}
	// looked at again here: restoring the box may have brought mounts back
	mounts, err := mountPoints()
	if err != nil {
		return set(RebuildAppFailed, "the mounted disks cannot be read: "+err.Error(), nil)
	}
	if absent := absentPaths(sourcePaths(manifest), mounts); len(absent) > 0 && !slices.Contains(job.AllowMissing, app.Name) {
		return set(RebuildAppSkipped, "not mounted: "+strings.Join(absent, ", "), nil)
	}

	if err := set(RebuildAppRunning, "", nil); err != nil {
		return err
	}
	var installed *ComposeApp
	if !app.Reinstall {
		apps, err := r.Installed(ctx)
		if err != nil {
			return set(RebuildAppFailed, err.Error(), nil)
		}
		installed = apps[app.Name]
	}
	report, err := rebuildRestoreApp(ctx, installed, r.Docker, r.Restorer, r.Install,
		RestoreOptions{Destination: job.Destination, App: app.Name, Stamp: app.Stamp, NoData: job.Mode == RebuildModeClone && !app.Data})
	switch {
	case err != nil:
		return set(RebuildAppFailed, err.Error(), nil)
	case len(report.Missing) > 0:
		return set(RebuildAppPartial, "not everything the backup holds was put back", report.Missing)
	}

	return set(RebuildAppDone, "", nil)
}
