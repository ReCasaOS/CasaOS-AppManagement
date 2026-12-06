package service

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

// vmDirs points the copy of the VM definitions, with its place among the box's paths, and
// the folder a rebuild hands it over in at the test's own.
func vmDirs(t *testing.T) {
	t.Helper()
	was, wasHand, wasPaths := vmDefinitionsPath, vmHandoffDir, systemPaths
	root := t.TempDir()
	at := slices.Index(systemPaths, was)
	vmDefinitionsPath, vmHandoffDir = filepath.Join(root, "virt-definitions"), filepath.Join(root, "virt-definitions-restored")
	systemPaths = slices.Replace(slices.Clone(systemPaths), at, at+1, vmDefinitionsPath)
	t.Cleanup(func() { vmDefinitionsPath, vmHandoffDir, systemPaths = was, wasHand, wasPaths })
}

const (
	machineIndex = `{"vms":[{"name":"aa11","uuid":"u1","title":"Debian","disks":["/DATA/VM/aa11.qcow2"]}]}`
	backupIndex  = `{"vms":[{"name":"aa11","uuid":"u1","title":"Debian","disks":["/DATA/VM/aa11.qcow2"]},{"name":"bb22","uuid":"u2","title":"Windows 11","disks":["/DATA/VM/bb22.qcow2","/DATA/VM/bb22-1.qcow2"]}]}`
)

// writeDefinitions makes dir a copy of the definitions whose index is index.
func writeVMCopy(t *testing.T, dir, index string) {
	t.Helper()
	assert.NilError(t, os.RemoveAll(dir))
	assert.NilError(t, os.MkdirAll(dir, 0o700))
	assert.NilError(t, os.WriteFile(filepath.Join(dir, "index.json"), []byte(index), 0o600))
	assert.NilError(t, os.WriteFile(filepath.Join(dir, "aa11.xml"), []byte("<domain/>"), 0o600))
}

func vmIndexNow(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if os.IsNotExist(err) {
		return ""
	}
	assert.NilError(t, err)

	return string(raw)
}

func vmOperation() BackupOperation {
	return BackupOperation{Source: vmDefinitionsPath, Target: vmDefinitionsPath, Destination: "virt-definitions", Directory: true}
}

// vmBackup is a backup of the box that holds a copy of the definitions: its mirror leaves the
// backup's copy where this machine's was.
func vmBackup(t *testing.T) *fakeRestorer {
	t.Helper()
	restorer := boxBackupWith(t, nil, vmOperation())
	restorer.onDir = func(hostPath string) {
		if hostPath == vmDefinitionsPath {
			writeVMCopy(t, vmDefinitionsPath, backupIndex)
		}
	}

	return restorer
}

func TestTheVMDefinitionsAreAPathOfTheBox(t *testing.T) {
	assert.Assert(t, slices.Contains(systemBackupPaths(), vmDefinitionsPath))
	assert.Assert(t, systemRestorable(vmDefinitionsPath))
	assert.Assert(t, tightened(vmDefinitionsPath))
	assert.Equal(t, vmDefinitionsPath, "/var/lib/casaos/virt-definitions")
}

func TestTheInventoryNeverCapsNorDoublesTheDefinitions(t *testing.T) {
	fs := systemFS{
		List: func(dir string) ([]systemChild, error) {
			if dir == systemDataRoot {
				return []systemChild{{Name: "virt-definitions"}, {Name: "virt-definitions-restored"}}, nil
			}
			return nil, nil
		},
		Size:   func(string) int64 { return 60 << 20 },
		Exists: func(p string) bool { return p == vmDefinitionsPath },
	}

	entries, err := SystemBackupInventory(fs)
	assert.NilError(t, err)
	var got []BackupEntry
	for _, e := range entries {
		if e.Path == vmDefinitionsPath || e.Path == vmHandoffDir {
			got = append(got, e)
		}
	}
	assert.Equal(t, len(got), 1, "%+v", got)
	assert.Equal(t, got[0].Path, vmDefinitionsPath)
	assert.Equal(t, got[0].Skip, "")
}

func TestACloneLeavesTheVMDefinitions(t *testing.T) {
	class, reason := cloneLeft(vmDefinitionsPath)
	assert.Equal(t, class, "machine")
	assert.Equal(t, reason, "the other box's virtual machines: their disks are not on this machine")
	assert.Equal(t, cloneLeftOut(vmDefinitionsPath), reason)
}

func TestTheIndexIsReadWithItsTitlesAndDisks(t *testing.T) {
	dir := t.TempDir()
	writeVMCopy(t, dir, backupIndex)

	vms, err := vmIndexIn(dir)
	assert.NilError(t, err)
	assert.DeepEqual(t, vms, []heldVM{
		{Name: "aa11", Title: "Debian", Disks: []string{"/DATA/VM/aa11.qcow2"}},
		{Name: "bb22", Title: "Windows 11", Disks: []string{"/DATA/VM/bb22.qcow2", "/DATA/VM/bb22-1.qcow2"}},
	})
}

func TestAnIndexWithABadNameDropsThatEntry(t *testing.T) {
	vms, err := parseVMIndex([]byte(`{"vms":[{"name":"../x","title":"Evil"},{"name":"","title":"None"},{"name":"ok"}]}`))
	assert.NilError(t, err)
	assert.DeepEqual(t, vms, []heldVM{{Name: "ok", Title: "ok"}})

	_, err = parseVMIndex([]byte(`{"vms":[{"na`))
	assert.Assert(t, err != nil)
}

func TestNoIndexIsNoVM(t *testing.T) {
	vms, err := vmIndexIn(filepath.Join(t.TempDir(), "absent"))
	assert.NilError(t, err)
	assert.Equal(t, len(vms), 0)
}

// ---- the restore

func TestAPlainRestoreKeepsThisMachinesDefinitions(t *testing.T) {
	moduleDirs(t)
	vmDirs(t)
	writeVMCopy(t, vmDefinitionsPath, machineIndex)

	report, err := RestoreSystemBackup(context.Background(), vmBackup(t), &fakeUnits{}, boxRestore)
	assert.NilError(t, err)
	assert.Equal(t, vmIndexNow(t, vmDefinitionsPath), machineIndex)
	assert.Equal(t, len(report.VMs), 2)
	_, err = os.Stat(vmHandoffDir)
	assert.Assert(t, os.IsNotExist(err), "a plain restore hands nothing over")
}

func TestAPlainRestoreOnAMachineWithoutDefinitionsLeavesNone(t *testing.T) {
	moduleDirs(t)
	vmDirs(t)

	_, err := RestoreSystemBackup(context.Background(), vmBackup(t), &fakeUnits{}, boxRestore)
	assert.NilError(t, err)
	_, err = os.Stat(vmDefinitionsPath)
	assert.Assert(t, os.IsNotExist(err), "the backup's definitions were left in place")
}

func TestAPlainRestoreNamesTheVMsThisMachineLacks(t *testing.T) {
	moduleDirs(t)
	vmDirs(t)
	writeVMCopy(t, vmDefinitionsPath, machineIndex)

	report, err := RestoreSystemBackup(context.Background(), vmBackup(t), &fakeUnits{}, boxRestore)
	assert.NilError(t, err)
	assert.Assert(t, slices.Contains(report.Notes, "the backup names virtual machines this machine does not have: Windows 11"), "%v", report.Notes)
}

func TestARebuildHandsTheBackupsDefinitionsOver(t *testing.T) {
	moduleDirs(t)
	vmDirs(t)
	writeVMCopy(t, vmDefinitionsPath, machineIndex)
	// what an earlier, cut rebuild left
	writeVMCopy(t, vmHandoffDir, `{"vms":[{"name":"old"}]}`)
	opts := boxRestore
	opts.Rebuild = true

	report, err := RestoreSystemBackup(context.Background(), vmBackup(t), &fakeUnits{}, opts)
	assert.NilError(t, err)
	assert.Equal(t, vmIndexNow(t, vmHandoffDir), backupIndex)
	assert.Equal(t, vmIndexNow(t, vmDefinitionsPath), machineIndex)
	assert.DeepEqual(t, report.VMs, []heldVM{
		{Name: "aa11", Title: "Debian", Disks: []string{"/DATA/VM/aa11.qcow2"}},
		{Name: "bb22", Title: "Windows 11", Disks: []string{"/DATA/VM/bb22.qcow2", "/DATA/VM/bb22-1.qcow2"}},
	})
	for _, note := range report.Notes {
		assert.Assert(t, note != "the backup names virtual machines this machine does not have: Windows 11", "a rebuild puts them back: no note")
	}
}

func TestACutMirrorStillPutsTheDefinitionsBack(t *testing.T) {
	moduleDirs(t)
	vmDirs(t)
	writeVMCopy(t, vmDefinitionsPath, machineIndex)

	_, err := RestoreSystemBackup(context.Background(), halfMirror{vmBackup(t)}, &fakeUnits{}, boxRestore)
	assert.ErrorContains(t, err, "the link dropped")
	assert.Equal(t, vmIndexNow(t, vmDefinitionsPath), machineIndex)
}

func TestTheDefinitionsComeBackAtStartAfterACut(t *testing.T) {
	moduleDirs(t)
	vmDirs(t)
	useRebuildFile(t)
	writeVMCopy(t, vmDefinitionsPath, machineIndex)
	assert.NilError(t, keepAsideIn(moduleKeptDir, restoreKeptPaths()))
	// the mirror ran, then the power went
	writeVMCopy(t, vmDefinitionsPath, backupIndex)

	Rebuilder{Units: &fakeUnits{}}.RecoverAtStart()
	assert.Equal(t, vmIndexNow(t, vmDefinitionsPath), machineIndex)
}

func TestABackupWithoutDefinitionsSaysNothing(t *testing.T) {
	moduleDirs(t)
	vmDirs(t)
	writeVMCopy(t, vmDefinitionsPath, machineIndex)

	report, err := RestoreSystemBackup(context.Background(), boxBackupWith(t, nil, etcOperation), &fakeUnits{}, boxRestore)
	assert.NilError(t, err)
	assert.Equal(t, len(report.VMs), 0)
	assert.Equal(t, vmIndexNow(t, vmDefinitionsPath), machineIndex)
	for _, note := range report.Notes {
		assert.Assert(t, !strings.Contains(note, "virtual machines"), note)
	}
}

// A clone is a rebuild that leaves the machine itself out: no VM is handed over, none asked for.
func TestACloneAsksForNoVM(t *testing.T) {
	moduleDirs(t)
	vmDirs(t)
	writeVMCopy(t, vmDefinitionsPath, machineIndex)
	opts := boxRestore
	opts.Rebuild, opts.Clone = true, true

	report, err := RestoreSystemBackup(context.Background(), vmBackup(t), &fakeUnits{}, opts)
	assert.NilError(t, err)
	assert.Equal(t, len(report.VMs), 0)
	assert.Equal(t, vmIndexNow(t, vmDefinitionsPath), machineIndex)
	_, err = os.Stat(vmHandoffDir)
	assert.Assert(t, os.IsNotExist(err), "a clone hands no definition over")
}
