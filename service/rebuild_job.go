package service

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/constants"
)

// A rebuild of the box from one of its backups: the box first, then the apps one after
// another. It is a document on disk, written before each step, so that a page closed, a
// service restarted or a power cut leaves something to read and to pick up again.

// The phases of a rebuild.
const (
	RebuildPhaseBox         = "box"
	RebuildPhaseApps        = "apps"
	RebuildPhaseInterrupted = "interrupted" // cut short by a restart: nothing resumes by itself
	RebuildPhaseFailed      = "failed"      // the box did not come back: no app was tried
	RebuildPhaseReport      = "report"
)

// The states of an app in a rebuild.
const (
	RebuildAppTodo    = "todo"
	RebuildAppRunning = "running"
	RebuildAppDone    = "done"
	RebuildAppPartial = "partial" // restored without everything the backup holds
	RebuildAppFailed  = "failed"
	RebuildAppSkipped = "skipped"
)

// The modes of a rebuild: the box as it was, or a clone that keeps this box's identity.
const (
	RebuildModeRebuild = "rebuild"
	RebuildModeClone   = "clone"
)

// RebuildApp is one app of a rebuild.
type RebuildApp struct {
	Name    string            `json:"name"`
	Stamp   string            `json:"stamp"`
	State   string            `json:"state"`
	Reason  string            `json:"reason,omitempty"`
	Missing []BackupOperation `json:"missing,omitempty"`
	// Reinstall has the app installed again from the backup, though it looks installed: a
	// restore of it was cut short or did not bring everything.
	Reinstall bool `json:"reinstall,omitempty"`
	// Folders are the host folders its backup holds, to see which apps share one.
	Folders []string `json:"folders,omitempty"`
	// Data asks, in a clone, for the app's data too: without it only the app is installed.
	Data bool `json:"data,omitempty"`
}

// RebuildPaused is a scheduled task the closing of a rebuild leaves off.
type RebuildPaused struct {
	Kind        string `json:"kind"` // "sync", "backup" or "verification"
	Name        string `json:"name"`
	Destination string `json:"destination"`
	Reason      string `json:"reason"`
}

// Rebuild is the document.
type Rebuild struct {
	Destination string       `json:"destination"`
	Mode        string       `json:"mode,omitempty"`
	BoxStamp    string       `json:"box_stamp"`
	BoxDone     bool         `json:"box_done,omitempty"`
	Phase       string       `json:"phase"`
	Error       string       `json:"error,omitempty"`
	Apps        []RebuildApp `json:"apps"`
	// AllowMissing are the apps to restore though a disk of theirs is not mounted.
	AllowMissing []string        `json:"allow_missing,omitempty"`
	Paused       []RebuildPaused `json:"paused,omitempty"`
	// Shared are the folders two of the apps both hold, named in the report.
	Shared []string `json:"shared,omitempty"`
	// BoxNotes are what the box's restore says came back and needs a look; each pass replaces them.
	BoxNotes  []string  `json:"box_notes,omitempty"`
	// Modules are the modules the backup of the box had, installed again after the apps.
	Modules []RebuildModule `json:"modules,omitempty"`
	// VMs are the virtual machines the box backup holds the definitions of, and what came of
	// putting each back.
	VMs []RebuildVM `json:"vms,omitempty"`
	Abort     bool      `json:"abort,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

// RebuildPath is where it is kept: under the data folder, and left out of the box backup,
// so that restoring the box does not take it away.
var RebuildPath = filepath.Join(constants.DefaultDataPath, "rebuild.json")

var rebuildFileLock sync.Mutex

// LoadRebuild is the rebuild there is, or (nil, nil) when there is none. A file that cannot
// be read is an error and never "none": what is held while a rebuild is open stays held.
func LoadRebuild() (*Rebuild, error) {
	rebuildFileLock.Lock()
	defer rebuildFileLock.Unlock()

	content, err := os.ReadFile(RebuildPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the rebuild under way cannot be read: %w", err)
	}

	job := &Rebuild{}
	if err := stdjson.Unmarshal(content, job); err != nil {
		return nil, fmt.Errorf("the rebuild under way cannot be read: %w", err)
	}

	return job, nil
}

func saveRebuild(job *Rebuild) error {
	encoded, err := stdjson.MarshalIndent(job, "", "  ")
	if err != nil {
		return err
	}

	rebuildFileLock.Lock()
	defer rebuildFileLock.Unlock()

	if err := os.MkdirAll(filepath.Dir(RebuildPath), 0o700); err != nil {
		return err
	}
	return writeSecret(RebuildPath, encoded)
}

func removeRebuild() error {
	rebuildFileLock.Lock()
	defer rebuildFileLock.Unlock()

	if err := os.Remove(RebuildPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return nil
}
