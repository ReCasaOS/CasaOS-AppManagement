package service

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// A rebuilt box gets the modules of its backup again: once the apps are back, each module the
// backup of the box had is installed by the core's assistant, one at a time, at the version the
// catalogue names. What comes of a module is the module's: none of it fails the rebuild.

// RebuildModule is one module of the backup, and what came of installing it again.
type RebuildModule struct {
	Name  string `json:"name"`
	State string `json:"state"`
	// Step and Code are the assistant's, for a module that was refused or failed.
	Step string `json:"step,omitempty"`
	Code string `json:"code,omitempty"`
	// Nonce is that of the run under way, to find it again after a restart.
	Nonce string `json:"nonce,omitempty"`
}

const (
	RebuildModuleTodo      = "todo"
	RebuildModuleRunning   = "running"
	RebuildModuleInstalled = "installed"
	// RebuildModulePresent is a module this machine already had.
	RebuildModulePresent = "present"
	RebuildModuleRefused = "refused"
	RebuildModuleFailed  = "failed"
	// RebuildModuleCut is a run that left no result.
	RebuildModuleCut = "cut"
	// RebuildModuleSkipped is a module the rebuild was stopped before.
	RebuildModuleSkipped = "skipped"
)

// How long a module is waited for; variables so a test does not wait.
var (
	// a box that has just been installed may still be updating its packages
	moduleBusyWait  = time.Minute
	moduleBusyTries = 10
	// the packages of a module can be hundreds of megabytes on a slow line
	moduleLimit = 60 * time.Minute
	modulePoll  = 2 * time.Second
	// the unit of a job has 420 seconds to undo what it did when it is stopped
	moduleStopWait = 8 * time.Minute
	// a run that said its result is given this long to leave before the next one starts
	moduleEndWait = 30 * time.Second
)

// mergeModules adds the names a box restore read to the modules of the job: one already
// there keeps what came of it.
func mergeModules(was []RebuildModule, names []string) []RebuildModule {
	modules := slices.Clone(was)
	for _, name := range names {
		if !moduleNameRe.MatchString(name) || slices.ContainsFunc(modules, func(m RebuildModule) bool { return m.Name == name }) {
			continue
		}
		modules = append(modules, RebuildModule{Name: name, State: RebuildModuleTodo})
	}
	slices.SortFunc(modules, func(a, b RebuildModule) int { return cmp.Compare(a.Name, b.Name) })

	return modules
}

// resumeModules has the modules that did not come back tried again; one whose run may still
// be under way keeps its nonce, and is waited for.
func resumeModules(modules []RebuildModule) {
	for i, m := range modules {
		switch m.State {
		case RebuildModuleRefused, RebuildModuleFailed, RebuildModuleCut, RebuildModuleSkipped:
			modules[i] = RebuildModule{Name: m.Name, State: RebuildModuleTodo}
		}
	}
}

func rebuildAborted() bool {
	job, err := LoadRebuild()

	return err == nil && job != nil && job.Abort
}

// restoreModules installs the modules of the job that are still to do. It returns an error
// only when the document cannot be read or written.
func (r Rebuilder) restoreModules(_ context.Context) error {
	if r.Modules == nil {
		return nil
	}
	job, err := LoadRebuild()
	if err != nil || job == nil {
		return errors.Join(ErrNoRebuild, err)
	}
	for i := range job.Modules {
		// read again before each: an abort is written into the document
		if job, err = LoadRebuild(); err != nil || job == nil {
			return errors.Join(ErrNoRebuild, err)
		}
		if job.Abort || i >= len(job.Modules) {
			break
		}
		module := job.Modules[i]
		switch module.State {
		case RebuildModuleTodo:
			if modulePresent(module.Name) {
				// its settings have just come back with the box
				r.restartModule(module.Name)
				err = setModule(i, RebuildModule{Name: module.Name, State: RebuildModulePresent})
			} else {
				err = r.installModule(i, module.Name, "")
			}
		case RebuildModuleRunning:
			err = r.installModule(i, module.Name, module.Nonce)
		}
		if err != nil {
			return err
		}
	}

	_, err = updateRebuild(func(job *Rebuild) error {
		for i := range job.Modules {
			if job.Abort && job.Modules[i].State == RebuildModuleTodo {
				job.Modules[i].State = RebuildModuleSkipped
			}
		}

		return nil
	})

	return err
}

func setModule(i int, module RebuildModule) error {
	_, err := updateRebuild(func(job *Rebuild) error {
		if i < len(job.Modules) && job.Modules[i].Name == module.Name {
			job.Modules[i] = module
		}

		return nil
	})

	return err
}

func (r Rebuilder) restartModule(name string) {
	unit := r.Modules.Unit(name)
	if unit == "" || r.Units == nil || !r.Units.Active(unit) {
		return
	}
	if err := r.Units.Restart(unit); err != nil {
		logger.Error("a module did not restart after its settings came back", zap.Error(err), zap.String("module", name))
	}
}

// installModule installs one module and writes what came of it; nonce is that of a run the
// last process started, "" when there is none.
func (r Rebuilder) installModule(i int, name, nonce string) error {
	set := func(state, step, code string) error {
		return setModule(i, RebuildModule{Name: name, State: state, Step: step, Code: code})
	}
	for try := 1; ; try++ {
		started := true
		if nonce == "" {
			if modulePresent(name) {
				// installed meanwhile, from the Modules window
				return set(RebuildModuleInstalled, "", "")
			}
			var err error
			if nonce, err = newModuleNonce(); err != nil {
				return set(RebuildModuleFailed, "", "start_failed")
			}
			// written before the run starts: a restart finds the run again
			if err := setModule(i, RebuildModule{Name: name, State: RebuildModuleRunning, Nonce: nonce}); err != nil {
				return err
			}
			if err := r.Modules.Start("install", name, nonce); err != nil {
				// the unit of the last run may still be there: tried again like a busy box
				logger.Error("the install of a module could not be started", zap.Error(err), zap.String("module", name))
				started = false
			}
		}
		var run moduleRun
		why := ""
		if started {
			run, why = r.awaitModule(name, nonce, true)
		}
		nonce = ""

		switch {
		case !started:
		case run.Found && run.Result.Kind == "ok":
			return set(RebuildModuleInstalled, "", "")
		case run.Found && run.Result.Kind == "refused" && run.Result.Code != "busy":
			return set(RebuildModuleRefused, "", run.Result.Code)
		case run.Found && run.Result.Kind == "refused":
			// busy: tried again below
		case run.Found:
			code := run.Result.Code
			if run.Result.Undo == "rollback_incomplete" {
				code = r.cleanModule(name, code)
			}

			return set(RebuildModuleFailed, run.Result.Step, code)
		case modulePresent(name):
			// no result of this run in the log, which may be a later run's by now: the fiche
			// is what says the module is installed
			return set(RebuildModuleInstalled, "", "")
		case why != "":
			if run.Seen {
				why = r.cleanModule(name, why)
			}

			return set(RebuildModuleFailed, "", why)
		case !run.Seen:
			// refused before it held the assistant's lock, which writes nothing in the log
		default:
			return set(RebuildModuleCut, "", r.cleanModule(name, ""))
		}

		switch {
		case try >= moduleBusyTries && !started:
			return set(RebuildModuleFailed, "", "start_failed")
		case try >= moduleBusyTries:
			return set(RebuildModuleRefused, "", "busy")
		case !pauseUnlessAborted(moduleBusyWait):
			// stopped: left to do, and said skipped with the others
			return set(RebuildModuleTodo, "", "")
		}
	}
}

// pauseUnlessAborted waits, and says false as soon as the rebuild is stopped.
func pauseUnlessAborted(wait time.Duration) bool {
	for end := time.Now().Add(wait); ; {
		if rebuildAborted() {
			return false
		}
		left := time.Until(end)
		if left <= 0 {
			return true
		}
		time.Sleep(min(left, modulePoll))
	}
}

// awaitModule waits for the run to end. Past the limit, or when the rebuild is stopped and
// heedAbort is set, its unit is stopped and given the time to undo what it did; why then
// says which, "timeout" or "interrupted".
func (r Rebuilder) awaitModule(name, nonce string, heedAbort bool) (run moduleRun, why string) {
	deadline := time.Now().Add(moduleLimit)
	var foundAt time.Time
	for {
		run = r.Modules.Look(name, nonce)
		if run.Ended {
			return run, ""
		}
		if run.Found {
			if foundAt.IsZero() {
				foundAt = time.Now()
			} else if time.Since(foundAt) > moduleEndWait {
				return run, ""
			}
		}
		switch {
		case time.Now().After(deadline):
			why = "timeout"
		case heedAbort && rebuildAborted():
			why = "interrupted"
		}
		if why != "" {
			if !run.Seen {
				// nothing of this run in the log: the unit, if one runs, is not this run's
				return run, why
			}
			if err := r.Modules.Stop(name); err != nil {
				logger.Error("the run of a module could not be stopped", zap.Error(err), zap.String("module", name))
			}
			for stopBy := time.Now().Add(moduleStopWait); ; {
				run = r.Modules.Look(name, nonce)
				if run.Ended || time.Now().After(stopBy) {
					return run, why
				}
				time.Sleep(modulePoll)
			}
		}
		time.Sleep(modulePoll)
	}
}

// cleanModule removes what an install left half done, so the module can be installed from
// the Modules window, and returns code with what could not be cleaned said behind it. A
// module that has its fiche is installed, and is never removed here.
func (r Rebuilder) cleanModule(name, code string) string {
	if modulePresent(name) {
		return code
	}
	clean := false
	if nonce, err := newModuleNonce(); err == nil {
		if err := r.Modules.Start("remove", name, nonce); err == nil {
			run, _ := r.awaitModule(name, nonce, false)
			clean = run.Found && run.Result.Kind == "ok"
		} else {
			logger.Error("what an install left of a module could not be removed", zap.Error(err), zap.String("module", name))
		}
	}
	switch {
	case clean:
		return code
	case code == "":
		return "not cleaned"
	}

	return code + "; not cleaned"
}
