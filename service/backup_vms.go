package service

import (
	stdjson "encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ReCasaOS/CasaOS-Common/utils/constants"
)

// The VM module keeps a copy of each VM's definition (libvirt holds them on the system
// disk): one folder with an index. The backup of the box takes it; a rebuild hands it to the
// module, which defines the VMs whose disks are still on the machine.

// vmDefinitionsPath is the module's [definitions] Path: a direct child of the data folder, so
// the inventory of the data folder finds it already on the fixed list, uncapped.
var vmDefinitionsPath = "/var/lib/casaos/virt-definitions"

// vmHandoffDir is where a rebuild holds the backup's copy until the module has put it back.
var vmHandoffDir = filepath.Join(constants.DefaultDataPath, "virt-definitions-restored")

const vmIndexName = "index.json"

// vmModule is the name of the VM module in the catalogue.
const vmModule = "virt"

// heldVM is one VM a copy of the definitions names.
type heldVM struct {
	Name  string   `json:"name"`
	Title string   `json:"title"`
	Disks []string `json:"disks,omitempty"`
}

// vmNameRe is what the module names a VM's files after: never a path.
var vmNameRe = regexp.MustCompile(`^[0-9A-Za-z_][0-9A-Za-z_.-]{0,63}$`)

// parseVMIndex reads an index. It comes from a backup, so from outside: an entry whose name
// could not be a file name is dropped.
func parseVMIndex(raw []byte) ([]heldVM, error) {
	var index struct {
		VMs []heldVM `json:"vms"`
	}
	if err := stdjson.Unmarshal(raw, &index); err != nil {
		return nil, err
	}

	vms := []heldVM{}
	for _, vm := range index.VMs {
		if !vmNameRe.MatchString(vm.Name) {
			continue
		}
		if vm.Title == "" {
			vm.Title = vm.Name
		}
		vms = append(vms, vm)
	}

	return vms, nil
}

// vmIndexIn is the VMs the copy in dir names; none when there is no copy.
func vmIndexIn(dir string) ([]heldVM, error) {
	raw, err := os.ReadFile(filepath.Join(dir, vmIndexName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	return parseVMIndex(raw)
}

// vmsNotHere is the note of a restore that defines nothing: the VMs the backup names that
// this machine does not have, "" when it has them all.
func vmsNotHere(held, here []heldVM) string {
	var absent []string
	for _, vm := range held {
		if !slices.ContainsFunc(here, func(h heldVM) bool { return h.Name == vm.Name }) {
			absent = append(absent, vm.Title)
		}
	}
	if len(absent) == 0 {
		return ""
	}

	return "the backup names virtual machines this machine does not have: " + strings.Join(absent, ", ")
}

// restoreKeptPaths is what a restore that is not a clone keeps of this machine while the
// backup's folders are mirrored over it: the state of the machine, not data.
func restoreKeptPaths() []string {
	return append([]string{moduleFichesDir(), vmDefinitionsPath}, moduleSamples()...)
}

// handVMsOver moves the copy the mirror just left, which is the backup's, to where a rebuild
// keeps it for the VM module; this machine's own copy is then put back in its place.
func handVMsOver() error {
	if err := os.RemoveAll(vmHandoffDir); err != nil {
		return err
	}

	return os.Rename(vmDefinitionsPath, vmHandoffDir)
}
