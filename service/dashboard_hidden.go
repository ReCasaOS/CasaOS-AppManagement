package service

import (
	stdjson "encoding/json"
	"os"
	"slices"
	"sync"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// DashboardHiddenPath lists the apps whose icon the dashboard leaves out, for every
// account. It is a display choice and no protection: the file is apart from
// visibility.json so that nothing here can change who may see an app.
var DashboardHiddenPath = "/var/lib/casaos/dashboard-hidden.json"

// UpdateChecksOffPath lists the apps the owner took out of the update checks
// (CasaOS#171): no registry is asked for them, no badge is shown, and Update all and the
// nights leave them alone.
var UpdateChecksOffPath = "/var/lib/casaos/update-checks-off.json"

// UpdateWithoutCopyPath lists the apps the owner updates without a copy of their data first.
var UpdateWithoutCopyPath = "/var/lib/casaos/update-without-copy.json"

// DashboardHidden is the box's one list.
var DashboardHidden = &appList{path: &DashboardHiddenPath, what: "the list of apps hidden from the dashboard cannot be read, so none is hidden"}

// UpdateChecksOff is the apps whose updates are not checked. A file that cannot be read
// turns no check off: a badge shown again is the safe side.
var UpdateChecksOff = &appList{path: &UpdateChecksOffPath, what: "the list of apps whose update checks are off cannot be read, so every app is checked"}

// UpdateWithoutCopy is the apps updated without a copy first. A file that cannot be read
// turns no copy off: a copy taken is the safe side.
var UpdateWithoutCopy = &appList{path: &UpdateWithoutCopyPath, what: "the list of apps updated without a copy cannot be read, so every app is copied"}

// appList is a box-wide list of app names kept in one file.
type appList struct {
	mu   sync.RWMutex
	path *string
	what string // what a file that cannot be read means, for the log
}

// Has says whether app is in the list.
func (d *appList) Has(app string) bool {
	return slices.Contains(d.List(), app)
}

func (d *appList) read() ([]string, error) {
	content, err := os.ReadFile(*d.path)
	if os.IsNotExist(err) || (err == nil && len(content) == 0) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}

	apps := []string{}
	if err := stdjson.Unmarshal(content, &apps); err != nil {
		return nil, err
	}

	return apps, nil
}

// List returns the apps in the list. A file that cannot be read lists none.
func (d *appList) List() []string {
	d.mu.RLock()
	defer d.mu.RUnlock()

	apps, err := d.read()
	if err != nil {
		logger.Error(d.what, zap.Error(err), zap.String("path", *d.path))
		return []string{}
	}

	return apps
}

// Set puts app in the list or takes it out.
func (d *appList) Set(app string, hidden bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	apps, err := d.read()
	if err != nil {
		return err
	}
	if slices.Contains(apps, app) == hidden {
		return nil
	}
	if hidden {
		apps = append(apps, app)
	} else {
		apps = slices.DeleteFunc(apps, func(other string) bool { return other == app })
	}
	slices.Sort(apps)

	encoded, err := stdjson.MarshalIndent(apps, "", "  ")
	if err != nil {
		return err
	}

	return writeGitFile(*d.path, encoded) // temporary file, sync, rename, 0600
}
