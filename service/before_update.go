package service

import (
	"path"
	"path/filepath"
	"strings"
	"time"
)

// BeforeUpdateRoot is where the copies taken before an update are kept. A var so
// tests can point it elsewhere.
var BeforeUpdateRoot = "/DATA/.recasaos/before-update"

// appDataRoot holds the apps' own data folders. A var so tests can change it.
var appDataRoot = "/DATA/AppData"

// BeforeUpdateManifest says what a copy taken before an update holds and what it
// left out, so the app can be put back as it was.
type BeforeUpdateManifest struct {
	App     string    `json:"app"`
	TakenAt time.Time `json:"taken_at"`
	// From and To are the main image before and after the update
	From string `json:"from"`
	To   string `json:"to"`
	// Images maps each service to the ID of the image it ran before
	Images map[string]string `json:"images"`
	// Entries are the copies made
	Entries []BeforeUpdateEntry `json:"entries"`
	// NotCovered are paths the app uses that the copy does not hold
	NotCovered []string `json:"not_covered"`
	// Stamp names the copy in the tags of its images, "<app>:<service>-<stamp>"
	Stamp string `json:"stamp"`
	// Files are the compose files and the .env, saved under "compose/"
	Files []BeforeUpdateEntry `json:"files"`
	Bytes      int64    `json:"bytes"`
	// Complete is false until every entry has been copied
	Complete bool `json:"complete"`

	// saved holds the saved compose files and .env as read and checked, by their path in the
	// copy: nil until a read checks them
	saved map[string][]byte
}

// BeforeUpdateEntry is one copied path.
type BeforeUpdateEntry struct {
	Path string `json:"path"`
	// Copy is where it sits in the copy, "data/<n>"
	Copy string `json:"copy"`
	// Resolved is where Path led when the copy was taken (it may be a symlink): a put back
	// that finds it leading elsewhere writes nothing
	Resolved string `json:"resolved,omitempty"`
}

func beforeUpdateDir(app string) string {
	return filepath.Join(BeforeUpdateRoot, app)
}

// beforeUpdateEntries splits an app's inventory into what the copy takes (named
// volumes and the app's own AppData folder) and what it does not (shared folders
// like Media). Skipped entries are in neither list: the backup skips them too.
func beforeUpdateEntries(app string, inventory []BackupEntry) (covered, notCovered []BackupEntry) {
	own := filepath.ToSlash(filepath.Join(appDataRoot, app))

	for _, e := range inventory {
		// compose file and .env are saved on their own, so they are not "left out"
		if e.Skip != "" || e.Kind == BackupKindCompose || e.Kind == BackupKindEnv {
			continue
		}
		// shortcut: a folder that holds one left out of backups is left out of this copy, as
		// it was before backups filtered it (BackupEntry.Exclude); filter this copy and its
		// go-back too when somebody misses it there.
		if len(e.Exclude) > 0 {
			continue
		}

		// compare whole, cleaned path elements: /AppData/immich-other and
		// /AppData/immich/../Media are not immich's
		p := path.Clean(e.Path)
		if e.Kind == BackupKindVolume || p == own || strings.HasPrefix(p, own+"/") {
			covered = append(covered, e)
		} else {
			notCovered = append(notCovered, e)
		}
	}

	return covered, notCovered
}
