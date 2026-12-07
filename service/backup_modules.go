package service

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/utils/constants"
)

// The modules of a box are installed by the core's assistant, and the fiche of one
// (/etc/casaos/modules/<name>.json) is what says it is installed. A fiche is this machine's
// state, not data: a restore of the box never leaves the backup's fiches in place. It reads
// their names, which is what a rebuild installs again, and puts this machine's own back.

// etcCasaOS is the configuration folder as a backup of the box names it.
const etcCasaOS = "/etc/casaos"

// moduleNameRe is the core's rule for the name of a module (pkg/osmodule/manifest.go).
var moduleNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// moduleFichesDir is where the fiches of the installed modules are.
func moduleFichesDir() string { return path.Join(cloneEtcDir, "modules") }

// moduleKeptDir holds this machine's fiches while a restore mirrors the folder around them.
var moduleKeptDir = filepath.Join(constants.DefaultDataPath, "modules-kept")

// moduleNamesIn is the names of the fiches in dir, sorted: regular files <name>.json whose
// name is a module's. Anything else there is not a fiche.
// moduleSamples are the samples of settings the modules of this machine ship beside the
// settings. They are the machine's like the fiches: the assistant refuses to install a
// module over a file it did not write, so a backup's sample must not stay in its place.
func moduleSamples() []string {
	samples, _ := filepath.Glob(filepath.Join(cloneEtcDir, "*.sample"))

	return samples
}

func moduleNamesIn(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		name, isFiche := strings.CutSuffix(e.Name(), ".json")
		if isFiche && e.Type().IsRegular() && moduleNameRe.MatchString(name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	return names
}

// modulePresent is whether this machine has the fiche of the module.
func modulePresent(name string) bool {
	if !moduleNameRe.MatchString(name) {
		return false
	}
	info, err := os.Lstat(filepath.Join(moduleFichesDir(), name+".json"))

	return err == nil && info.Mode().IsRegular()
}

// modulesNotHere is the sentence about the modules a backup names and this machine lacks,
// "" when it has them all.
func modulesNotHere(names []string) string {
	var absent []string
	for _, name := range names {
		if !modulePresent(name) {
			absent = append(absent, name)
		}
	}
	if len(absent) == 0 {
		return ""
	}

	return "the backup names modules this machine does not have: " + strings.Join(absent, ", ") + ": install them from the Modules window"
}
