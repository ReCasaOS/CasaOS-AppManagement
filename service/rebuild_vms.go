package service

import (
	"bytes"
	"cmp"
	"context"
	stdjson "encoding/json"
	"errors"
	"io/fs"
	"os/exec"
	"slices"
	"time"
)

// RebuildVM is one virtual machine of the old box, and what came of putting it back.
type RebuildVM struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	State string `json:"state"`
	// Detail is the disk that was not found, or why the VM did not come back.
	Detail string `json:"detail,omitempty"`
	// Notes are what a VM that came back came back without.
	Notes []string `json:"notes,omitempty"`
}

const (
	RebuildVMTodo = "todo"
	// the four answers of the VM module
	RebuildVMRestored    = "restored"
	RebuildVMPresent     = "present"
	RebuildVMMissingDisk = "missing_disk"
	RebuildVMRefused     = "refused"
	// the module could not be asked, or did not answer for this VM
	RebuildVMNotRestored = "not_restored"
	RebuildVMSkipped     = "skipped"
)

// vmCommandPath is the VM module's binary; its -restore-definitions flag does the work, and
// a version without the flag leaves with status 2.
const vmCommandPath = "/usr/bin/casaos-virt-management"

// vmRestoreLimit bounds the command: it downloads nothing and installs nothing.
var vmRestoreLimit = 10 * time.Minute

func runVMCommand(ctx context.Context, dir string) ([]byte, error) {
	return exec.CommandContext(ctx, vmCommandPath, "-restore-definitions", dir).Output()
}

// mergeVMs adds the VMs a box restore read to those of the job: one already there keeps
// what came of it.
func mergeVMs(was []RebuildVM, held []heldVM) []RebuildVM {
	vms := slices.Clone(was)
	for _, vm := range held {
		if !vmNameRe.MatchString(vm.Name) || slices.ContainsFunc(vms, func(v RebuildVM) bool { return v.Name == vm.Name }) {
			continue
		}
		vms = append(vms, RebuildVM{Name: vm.Name, Title: vm.Title, State: RebuildVMTodo})
	}
	slices.SortFunc(vms, func(a, b RebuildVM) int { return cmp.Compare(a.Name, b.Name) })

	return vms
}

// resumeVMs has the VMs that did not come back asked for again: the command can be run
// again, and a disk may have been plugged in since.
func resumeVMs(vms []RebuildVM) {
	for i, vm := range vms {
		switch vm.State {
		case RebuildVMMissingDisk, RebuildVMRefused, RebuildVMNotRestored, RebuildVMSkipped:
			vms[i] = RebuildVM{Name: vm.Name, Title: vm.Title, State: RebuildVMTodo}
		}
	}
}

// vmCommandFailure says, for the report, why the command gave nothing.
func vmCommandFailure(ctx context.Context, err error) string {
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return "the VM module took too long to put the machines back"
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return "the VM module is not installed"
	case errors.As(err, &exit) && exit.ExitCode() == 2:
		return "the VM module is too old to put machines back: update it from the Modules window"
	case errors.As(err, &exit):
		return "the VM module could not read the definitions or reach libvirt"
	}

	return "the VM module could not put the machines back: " + err.Error()
}

// vmAnswers reads what the command printed: its last line that is not empty, since its log
// goes to the same output.
func vmAnswers(out []byte) ([]RebuildVM, bool) {
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	var answer struct {
		VMs *[]RebuildVM `json:"vms"`
	}
	if err := stdjson.Unmarshal(bytes.TrimSpace(lines[len(lines)-1]), &answer); err != nil || answer.VMs == nil {
		return nil, false
	}

	return *answer.VMs, true
}

// restoreVMs has the VM module put back the VMs of the job that are still to do. Nothing
// that happens to a VM fails the rebuild: it returns an error only when the document cannot
// be read or written.
func (r Rebuilder) restoreVMs(ctx context.Context) error {
	job, err := LoadRebuild()
	if err != nil || job == nil {
		return errors.Join(ErrNoRebuild, err)
	}
	if !slices.ContainsFunc(job.VMs, func(vm RebuildVM) bool { return vm.State == RebuildVMTodo }) {
		return nil
	}

	// settle gives every VM still to do the state the answers hold for it, or else.
	settle := func(answers []RebuildVM, elseState, elseDetail string) error {
		_, err := updateRebuild(func(job *Rebuild) error {
			for i, vm := range job.VMs {
				if vm.State != RebuildVMTodo {
					continue
				}
				at := slices.IndexFunc(answers, func(a RebuildVM) bool { return a.Name == vm.Name })
				if at < 0 {
					job.VMs[i].State, job.VMs[i].Detail = elseState, elseDetail

					continue
				}
				answer := answers[at]
				switch answer.State {
				case RebuildVMRestored, RebuildVMPresent, RebuildVMMissingDisk, RebuildVMRefused:
					// the title is the one the backup gave: the command may leave it out
					job.VMs[i].State, job.VMs[i].Detail, job.VMs[i].Notes = answer.State, answer.Detail, answer.Notes
				default:
					job.VMs[i].State, job.VMs[i].Detail = RebuildVMNotRestored, "the VM module gave an answer this version does not know"
				}
			}

			return nil
		})

		return err
	}

	// the module's manifest came back with the backup whether or not the module did: only the
	// job says whether it is installed
	failed := slices.ContainsFunc(job.Modules, func(m RebuildModule) bool {
		return m.Name == vmModule && m.State != RebuildModuleInstalled && m.State != RebuildModulePresent
	})
	switch {
	case job.Abort:
		return settle(nil, RebuildVMSkipped, "")
	case r.VMCommand == nil, failed:
		// the definitions stay in the data folder until the rebuild is closed: resuming tries again
		return settle(nil, RebuildVMNotRestored, "the VM module could not be installed")
	}

	limited, cancel := context.WithTimeout(ctx, vmRestoreLimit)
	defer cancel()
	out, err := r.VMCommand(limited, vmHandoffDir)
	if err != nil {
		return settle(nil, RebuildVMNotRestored, vmCommandFailure(limited, err))
	}
	answers, ok := vmAnswers(out)
	if !ok {
		return settle(nil, RebuildVMNotRestored, "the VM module gave no answer that can be read")
	}

	return settle(answers, RebuildVMNotRestored, "the VM module said nothing of it")
}
