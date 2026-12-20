package service

import (
	stdjson "encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// Getting an app back when the process that stopped it did not survive to start
// it again.
//
// holdApp defers the release, which covers every way a backup can fail -- except
// the one where nothing runs at all: a kill, a crash, a power cut, an upgrade that
// restarts the service mid-copy. The containers are down, the code that knew about
// them is gone, and nothing on the box is looking. The app is simply off, and
// stays off until somebody notices.
//
// So the intention is written down before the first container is stopped, and
// erased after the last one is started. A file still there at startup is an app
// somebody's backup left behind.

// BackupHoldPath records which apps are being held still, and which containers
// were running when they were.
var BackupHoldPath = "/var/lib/casaos/backups/holding.json"

var backupHoldLock sync.Mutex

type heldRecord struct {
	Containers []string  `json:"containers"`
	Since      time.Time `json:"since"`
}

func readHeld() (map[string]heldRecord, error) {
	content, err := os.ReadFile(BackupHoldPath)
	if os.IsNotExist(err) || (err == nil && len(content) == 0) {
		return map[string]heldRecord{}, nil
	}
	if err != nil {
		return nil, err
	}

	held := map[string]heldRecord{}
	if err := stdjson.Unmarshal(content, &held); err != nil {
		return nil, err
	}

	return held, nil
}

func writeHeld(held map[string]heldRecord) error {
	encoded, err := stdjson.MarshalIndent(held, "", "  ")
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(BackupHoldPath), 0o700); err != nil {
		return err
	}

	temp := BackupHoldPath + ".tmp"
	if err := os.WriteFile(temp, encoded, 0o600); err != nil {
		return err
	}

	return os.Rename(temp, BackupHoldPath)
}

// rememberHeld writes down what is about to be stopped.
//
// Written BEFORE the first stop, not after the last: a crash between the two is
// exactly the case this exists for, and a note written afterwards would not be
// there yet.
func rememberHeld(app string, containers []string, now time.Time) error {
	if app == "" || len(containers) == 0 {
		return nil
	}

	backupHoldLock.Lock()
	defer backupHoldLock.Unlock()

	held, err := readHeld()
	if err != nil {
		return err
	}

	// what an earlier hold could not start back stays: only a start that worked takes it out
	for _, id := range held[app].Containers {
		if !slices.Contains(containers, id) {
			containers = append([]string{id}, containers...)
		}
	}
	held[app] = heldRecord{Containers: containers, Since: now}

	return writeHeld(held)
}

// forgetHeld takes out of the note the containers that are back, and the note once none is left.
func forgetHeld(app string, started []string) error {
	backupHoldLock.Lock()
	defer backupHoldLock.Unlock()

	held, err := readHeld()
	if err != nil {
		return err
	}

	record, ok := held[app]
	if !ok {
		return nil
	}

	record.Containers = slices.DeleteFunc(record.Containers, func(id string) bool { return slices.Contains(started, id) })
	if len(record.Containers) == 0 {
		delete(held, app)
	} else {
		held[app] = record
	}

	return writeHeld(held)
}

// RecoverHeldApps starts back anything a backup stopped and never restarted.
//
// Run at startup. Starting a container that is already running is what
// StartContainer does nothing about, so this is safe to run when the note is
// merely stale -- and a stale note is a far better problem than an app nobody
// noticed was off.
func RecoverHeldApps(docker containerStopStarter) {
	backupHoldLock.Lock()
	held, err := readHeld()
	backupHoldLock.Unlock()

	if err != nil {
		logger.Error("could not read which apps a backup was holding", zap.Error(err))
		return
	}

	apps := make([]string, 0, len(held))
	for app := range held {
		apps = append(apps, app)
	}
	// the last stopped first, as a release does: an app goes down after those that use it
	sort.Strings(apps)
	sort.SliceStable(apps, func(i, j int) bool { return held[apps[i]].Since.After(held[apps[j]].Since) })

	for _, app := range apps {
		record := held[app]
		logger.Error("an app was left stopped by a backup that did not finish; starting it again",
			zap.String("app", app), zap.Time("since", record.Since), zap.Int("containers", len(record.Containers)))

		// In reverse, the way a release does, so a stack whose services depend on
		// each other comes back the way it went down.
		recovered := true
		for i := len(record.Containers) - 1; i >= 0; i-- {
			if err := docker.StartContainer(record.Containers[i]); err != nil {
				recovered = false
				logger.Error("could not start a container back",
					zap.Error(err), zap.String("app", app), zap.String("container", record.Containers[i]))
			}
		}

		// The note survives a failure, so the next startup tries again. A daemon
		// that was not up yet is the likely reason, and clearing the note there
		// would leave the app off with nothing left pointing at it. The cost of
		// keeping it is an error in the log at every boot until somebody looks,
		// which is the point.
		if !recovered {
			continue
		}

		if err := forgetHeld(app, record.Containers); err != nil {
			logger.Error("could not clear the hold note", zap.Error(err), zap.String("app", app))
		}
	}
}
