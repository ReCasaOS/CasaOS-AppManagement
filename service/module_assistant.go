package service

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// The core's module assistant (`casaos module install|remove <name>`) is what installs a module:
// packages, checked download, unit, fiche. A rebuild runs it the way the core does, as a unit of
// its own, so that an install is not ended in the middle of dpkg when AppManagement restarts, and
// reads what came of it in the log the assistant keeps (the grammar is in the core's
// pkg/modulecmd/job.go):
//
//	CASAOS_MODULE_RESULT <nonce> <name> <ok|refused|failed> <step|-> <code|-> <undo> <time>
//
// A run that is refused before it holds the assistant's lock says so on its own output only and
// leaves the log as it was: nothing of its nonce is there.

// moduleResult is the result line of a run. Kind is "ok", "refused" or "failed".
type moduleResult struct{ Kind, Step, Code, Undo string }

// moduleRun is what is known of one run: Found, its result line is in the log; Seen, the log
// holds any line of this nonce (the run had the assistant's lock and wrote); Ended, its unit is gone.
type moduleRun struct {
	Result             moduleResult
	Found, Seen, Ended bool
}

// moduleAssistant runs the core's module assistant; a seam so a test does not touch systemd.
type moduleAssistant interface {
	// Start runs `casaos module <verb> <name> --yes` as the unit casaos-module-<name>.service.
	Start(verb, name, nonce string) error
	// Look reads the module's log and unit for the run with this nonce.
	Look(name, nonce string) moduleRun
	Stop(name string) error
	// Unit is the unit a fiche of this machine names, "" when it names none that passes the rule.
	Unit(name string) string
}

const (
	moduleBinary       = "/usr/bin/casaos"
	moduleLogDir       = "/var/log/casaos"
	moduleResultMarker = "CASAOS_MODULE_RESULT"
	moduleStepMarker   = "CASAOS_MODULE_STEP"
)

var (
	moduleNonceRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// the core's rule for the unit of a module (pkg/osmodule/manifest.go)
	moduleUnitRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:_.@-]{0,63}\.service$`)

	errNotAModuleRun = errors.New("not a module, not a verb or not a nonce of the module assistant")
)

func moduleJobUnit(name string) string { return "casaos-module-" + name + ".service" }

// moduleCommand is the command line the core starts a job of the assistant with
// (docs/os-modules.md, "The unit"): the same unit, with the same three properties.
func moduleCommand(verb, name, nonce string) []string {
	return []string{
		"systemd-run", "--quiet", "--no-block", "--collect", "--unit=" + moduleJobUnit(name),
		"--property=Type=exec", "--property=KillMode=mixed", "--property=TimeoutStopSec=420",
		"--setenv=CASAOS_MODULE_NONCE=" + nonce, "--",
		moduleBinary, "module", verb, name, "--yes",
	}
}

// parseModuleResult finds in log the result of the run of name with this nonce: its first
// result line. seen is whether any line of the run is there.
func parseModuleResult(log []byte, name, nonce string) (result moduleResult, found, seen bool) {
	lines := bufio.NewScanner(bytes.NewReader(log))
	lines.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for lines.Scan() {
		// what the commands print starts with "| ": only the first word is a marker
		fields := strings.Fields(lines.Text())
		if len(fields) < 3 || fields[1] != nonce || fields[2] != name {
			continue
		}
		switch fields[0] {
		case moduleStepMarker:
			seen = true
		case moduleResultMarker:
			seen = true
			if found || len(fields) < 7 {
				continue
			}
			if kind := fields[3]; kind != "ok" && kind != "refused" && kind != "failed" {
				continue
			}
			dash := func(word string) string {
				if word == "-" {
					return ""
				}

				return word
			}
			result, found = moduleResult{Kind: fields[3], Step: dash(fields[4]), Code: dash(fields[5]), Undo: dash(fields[6])}, true
		}
	}

	return result, found, seen
}

// newModuleNonce is a nonce of the kind the core gives a job: 32 hexadecimal digits.
func newModuleNonce() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}

	return hex.EncodeToString(raw), nil
}

type systemdModules struct{}

// SystemdModules runs the assistant on this box.
func SystemdModules() moduleAssistant { return systemdModules{} }

func (systemdModules) Start(verb, name, nonce string) error {
	if (verb != "install" && verb != "remove") || !moduleNameRe.MatchString(name) || !moduleNonceRe.MatchString(nonce) {
		return errNotAModuleRun
	}
	words := moduleCommand(verb, name, nonce)
	cmd := exec.Command(words[0], words[1:]...)
	// nothing of a job this process may itself have been started in
	for _, pair := range os.Environ() {
		if !strings.HasPrefix(pair, "CASAOS_MODULE_") {
			cmd.Env = append(cmd.Env, pair)
		}
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return errors.New(strings.TrimSpace(err.Error() + ": " + string(out)))
	}

	return nil
}

func (systemdModules) Look(name, nonce string) moduleRun {
	if !moduleNameRe.MatchString(name) {
		return moduleRun{Ended: true}
	}
	read := func() (moduleResult, bool, bool) {
		log, _ := os.ReadFile(filepath.Join(moduleLogDir, "module-"+name+".log"))

		return parseModuleResult(log, name, nonce)
	}
	run := moduleRun{}
	run.Result, run.Found, run.Seen = read()
	out, err := exec.Command("systemctl", "show", moduleJobUnit(name), "--property=LoadState", "--value").Output()
	// only a plain answer that systemd has no such unit ends the run: no answer does not
	run.Ended = err == nil && strings.TrimSpace(string(out)) == "not-found"
	if run.Ended && !run.Found {
		// a line written just before the unit left
		run.Result, run.Found, run.Seen = read()
	}

	return run
}

func (systemdModules) Stop(name string) error {
	if !moduleNameRe.MatchString(name) {
		return errNotAModuleRun
	}

	return exec.Command("systemctl", "stop", moduleJobUnit(name)).Run()
}

func (systemdModules) Unit(name string) string {
	if !moduleNameRe.MatchString(name) {
		return ""
	}
	content, err := os.ReadFile(filepath.Join(moduleFichesDir(), name+".json"))
	if err != nil {
		return ""
	}
	var fiche struct {
		Unit string `json:"unit"`
	}
	if stdjson.Unmarshal(content, &fiche) != nil || !moduleUnitRe.MatchString(fiche.Unit) {
		return ""
	}

	return fiche.Unit
}
