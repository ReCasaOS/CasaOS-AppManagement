package service

import (
	"errors"
	"context"
	stdjson "encoding/json"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

// moduleDirs points the configuration folder and the two set-aside folders at the test's own.
func moduleDirs(t *testing.T) {
	t.Helper()
	logInTempDir(t)
	moduleDirsOnly(t)
}

func writeFiches(t *testing.T, fiches map[string]string) {
	t.Helper()
	assert.NilError(t, os.RemoveAll(moduleFichesDir()))
	assert.NilError(t, os.MkdirAll(moduleFichesDir(), 0o755))
	for name, body := range fiches {
		assert.NilError(t, os.WriteFile(filepath.Join(moduleFichesDir(), name), []byte(body), 0o644))
	}
}

func fichesNow(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(moduleFichesDir())
	if os.IsNotExist(err) {
		return nil
	}
	assert.NilError(t, err)
	got := map[string]string{}
	for _, e := range entries {
		body, err := os.ReadFile(filepath.Join(moduleFichesDir(), e.Name()))
		assert.NilError(t, err)
		got[e.Name()] = string(body)
	}

	return got
}

// boxBackupWith is a backup of the box holding these operations, and a restorer whose mirror of
// /etc/casaos leaves the backup's fiches where this machine's were.
func boxBackupWith(t *testing.T, mirrored map[string]string, operations ...BackupOperation) *fakeRestorer {
	t.Helper()
	raw, err := stdjson.Marshal(BackupManifest{FormatVersion: BackupFormatVersion, App: SystemBackupName, Operations: operations})
	assert.NilError(t, err)

	return &fakeRestorer{
		files: map[string][]byte{path.Join(RootFor(SystemBackupName, restoreStamp), ManifestFileName): raw},
		onDir: func(hostPath string) {
			if hostPath == etcCasaOS {
				writeFiches(t, mirrored)
			}
		},
	}
}

var etcOperation = BackupOperation{Source: etcCasaOS, Target: etcCasaOS, Destination: "etc-casaos", Directory: true}

var boxRestore = SystemRestoreOptions{Destination: "offsite", Stamp: restoreStamp}

func TestModuleNamesInKeepsOnlyModuleNames(t *testing.T) {
	moduleDirs(t)
	writeFiches(t, map[string]string{"virt.json": "{}", "vuln-scan.json": "{}", "a b.json": "{}", "x.json.bak": "{}", "UP.json": "{}", "..json": "{}"})
	assert.NilError(t, os.Mkdir(filepath.Join(moduleFichesDir(), "mcp.json"), 0o755))
	assert.DeepEqual(t, moduleNamesIn(moduleFichesDir()), []string{"virt", "vuln-scan"})
	assert.Assert(t, moduleNamesIn(filepath.Join(moduleFichesDir(), "absent")) == nil)
	assert.Assert(t, modulePresent("virt"))
	assert.Assert(t, !modulePresent("mcp"), "a folder is not a fiche")
	assert.Assert(t, !modulePresent("../etc/passwd"))
}

func TestABoxRestoreKeepsTheFichesOfThisMachine(t *testing.T) {
	moduleDirs(t)
	writeFiches(t, map[string]string{"mcp.json": "A"})
	restorer := boxBackupWith(t, map[string]string{"virt.json": "B", "mcp.json": "B"}, etcOperation)

	report, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, boxRestore)
	assert.NilError(t, err)
	assert.DeepEqual(t, fichesNow(t), map[string]string{"mcp.json": "A"})
	assert.DeepEqual(t, report.Modules, []string{"mcp", "virt"})
	_, err = os.Stat(moduleKeptDir)
	assert.Assert(t, os.IsNotExist(err), "nothing stays set aside")
}

func TestABoxRestoreOnAMachineWithoutFichesLeavesNone(t *testing.T) {
	moduleDirs(t)
	restorer := boxBackupWith(t, map[string]string{"virt.json": "B"}, etcOperation)

	report, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, boxRestore)
	assert.NilError(t, err)
	_, err = os.Stat(moduleFichesDir())
	assert.Assert(t, os.IsNotExist(err), "a fiche of the backup is never left in place")
	assert.DeepEqual(t, report.Modules, []string{"virt"})
}

func TestAPlainRestoreNamesTheModulesThisMachineLacks(t *testing.T) {
	const note = "the backup names modules this machine does not have: virt: install them from the Modules window"
	for _, rebuild := range []bool{false, true} {
		moduleDirs(t)
		writeFiches(t, map[string]string{"mcp.json": "A"})
		restorer := boxBackupWith(t, map[string]string{"virt.json": "B", "mcp.json": "B"}, etcOperation)
		opts := boxRestore
		opts.Rebuild = rebuild

		report, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, opts)
		assert.NilError(t, err)
		said := false
		for _, n := range report.Notes {
			said = said || n == note
		}
		assert.Equal(t, said, !rebuild, "rebuild=%v notes=%v", rebuild, report.Notes)
	}
}

func TestACloneReadsTheNamesToo(t *testing.T) {
	moduleDirs(t)
	writeFiches(t, map[string]string{"mcp.json": "A"})
	restorer := boxBackupWith(t, map[string]string{"virt.json": "B"}, etcOperation)
	opts := boxRestore
	opts.Clone, opts.Rebuild = true, true

	report, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, opts)
	assert.NilError(t, err)
	assert.DeepEqual(t, report.Modules, []string{"virt"})
	assert.DeepEqual(t, fichesNow(t), map[string]string{"mcp.json": "A"})
	_, err = os.Stat(moduleKeptDir)
	assert.Assert(t, os.IsNotExist(err), "the clone's own list holds the folder")
}

func TestFichesSetAsideDoNotHoldAPlainRestore(t *testing.T) {
	moduleDirs(t)
	writeFiches(t, map[string]string{"mcp.json": "A"})
	assert.NilError(t, keepAsideIn(moduleKeptDir, []string{moduleFichesDir()}))
	assert.Assert(t, !keptPending())

	restorer := boxBackupWith(t, map[string]string{"virt.json": "B"}, etcOperation)
	_, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, boxRestore)
	assert.NilError(t, err)
	// the copies of the earlier, cut restore are this machine's: they win over what is live
	assert.DeepEqual(t, fichesNow(t), map[string]string{"mcp.json": "A"})
}

func TestRecoverAtStartPutsTheFichesBack(t *testing.T) {
	moduleDirs(t)
	useRebuildFile(t)
	writeFiches(t, map[string]string{"mcp.json": "A"})
	assert.NilError(t, keepAsideIn(moduleKeptDir, []string{moduleFichesDir()}))
	writeFiches(t, map[string]string{"virt.json": "B"})
	telemetry := path.Join(systemDataRoot, "telemetry.json")
	before, _ := os.ReadFile(telemetry)

	units := &fakeUnits{}
	Rebuilder{Units: units}.RecoverAtStart()

	assert.DeepEqual(t, fichesNow(t), map[string]string{"mcp.json": "A"})
	assert.Equal(t, len(units.stopped), 0)
	after, _ := os.ReadFile(telemetry)
	assert.Equal(t, string(after), string(before))
	_, err := os.Stat(moduleKeptDir)
	assert.Assert(t, os.IsNotExist(err))
}

func TestABackupWithoutEtcNamesNoModule(t *testing.T) {
	moduleDirs(t)
	writeFiches(t, map[string]string{"mcp.json": "A"})
	restorer := boxBackupWith(t, map[string]string{"virt.json": "B"}, BackupOperation{Source: "/etc/samba/smb.casa.conf", Target: "/etc/samba/smb.casa.conf", Destination: "smb"})

	report, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, boxRestore)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Modules), 0)
	assert.DeepEqual(t, fichesNow(t), map[string]string{"mcp.json": "A"})
}

var mcpOperation = BackupOperation{Source: mcpTokensPath, Target: mcpTokensPath, Destination: "mcp-tokens"}

func TestTheMCPTokensAreAPathOfTheBox(t *testing.T) {
	assert.Assert(t, slices.Contains(systemBackupPaths(), mcpTokensPath))
	assert.Assert(t, slices.Contains(systemSecretFiles, mcpTokensPath))
	assert.Assert(t, systemRestorable(mcpTokensPath))
	assert.Assert(t, tightened(mcpTokensPath))
}

func TestTheMCPTokensComeBackWhenTheModuleDoesNotRun(t *testing.T) {
	moduleDirs(t)
	restorer := boxBackupWith(t, nil, mcpOperation)
	units := &fakeUnits{}

	report, err := RestoreSystemBackup(context.Background(), restorer, units, boxRestore)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Restored), 1)
	assert.Equal(t, report.Restored[0].Target, mcpTokensPath)
	assert.DeepEqual(t, units.activeAsked, []string{mcpUnit})
}

func TestTheMCPTokensAreLeftWhenTheModuleRuns(t *testing.T) {
	moduleDirs(t)
	restorer := boxBackupWith(t, nil, mcpOperation)

	report, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{active: true}, boxRestore)
	assert.NilError(t, err)
	assert.Equal(t, len(restorer.restored), 0)
	const why = "the MCP module runs on this machine: its tokens are left as they are"
	assert.DeepEqual(t, report.Skipped, []BackupEntry{{Path: mcpTokensPath, Skip: why}})
	assert.DeepEqual(t, report.Notes, []string{"the MCP tokens were not put back: " + why})
}

func TestACloneLeavesTheMCPTokens(t *testing.T) {
	class, reason := cloneLeft(mcpTokensPath)
	assert.Equal(t, class, "identity")
	assert.Equal(t, reason, "the MCP tokens of the other box's accounts")
	assert.Equal(t, systemClass(mcpTokensPath), "identity")
}

// moduleDirsOnly is moduleDirs for a test that has already put the log and the data folder away.
func moduleDirsOnly(t *testing.T) {
	t.Helper()
	etc, kept, clone := cloneEtcDir, moduleKeptDir, cloneKeptDir
	root := t.TempDir()
	cloneEtcDir, moduleKeptDir, cloneKeptDir = filepath.Join(root, "etc"), filepath.Join(root, "modules-kept"), filepath.Join(root, "clone-kept")
	assert.NilError(t, os.MkdirAll(cloneEtcDir, 0o755))
	t.Cleanup(func() { cloneEtcDir, moduleKeptDir, cloneKeptDir = etc, kept, clone })
}

func writeSamples(t *testing.T, samples map[string]string) {
	t.Helper()
	old, _ := filepath.Glob(filepath.Join(cloneEtcDir, "*.sample"))
	for _, p := range old {
		assert.NilError(t, os.Remove(p))
	}
	for name, body := range samples {
		assert.NilError(t, os.WriteFile(filepath.Join(cloneEtcDir, name), []byte(body), 0o644))
	}
}

func samplesNow(t *testing.T) map[string]string {
	t.Helper()
	got := map[string]string{}
	found, _ := filepath.Glob(filepath.Join(cloneEtcDir, "*.sample"))
	for _, p := range found {
		body, err := os.ReadFile(p)
		assert.NilError(t, err)
		got[filepath.Base(p)] = string(body)
	}

	return got
}

// A module ships a sample of its settings beside them, and the assistant refuses to install over
// a file it did not write: the samples of the backup must not be left where a module goes.
func TestABoxRestoreLeavesTheSamplesOfThisMachine(t *testing.T) {
	for _, clone := range []bool{false, true} {
		moduleDirs(t)
		writeSamples(t, map[string]string{"mcp.conf.sample": "A"})
		assert.NilError(t, os.WriteFile(filepath.Join(cloneEtcDir, "casaos.conf"), []byte("mine"), 0o644))
		restorer := boxBackupWith(t, nil, etcOperation)
		restorer.onDir = func(string) {
			writeSamples(t, map[string]string{"mcp.conf.sample": "B", "virt-management.conf.sample": "B"})
			assert.NilError(t, os.WriteFile(filepath.Join(cloneEtcDir, "casaos.conf"), []byte("backup"), 0o644))
		}
		opts := boxRestore
		opts.Clone = clone

		_, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, opts)
		assert.NilError(t, err)
		assert.DeepEqual(t, samplesNow(t), map[string]string{"mcp.conf.sample": "A"})
		settings, _ := os.ReadFile(filepath.Join(cloneEtcDir, "casaos.conf"))
		assert.Equal(t, string(settings), "backup", "the settings are the backup's")
	}
}

func TestABoxRestoreOnAMachineWithoutModulesLeavesNoSample(t *testing.T) {
	moduleDirs(t)
	restorer := boxBackupWith(t, nil, etcOperation)
	restorer.onDir = func(string) { writeSamples(t, map[string]string{"mcp.conf.sample": "B"}) }

	_, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, boxRestore)
	assert.NilError(t, err)
	assert.Equal(t, len(samplesNow(t)), 0)
}

func TestFichesThatCannotBePutBackAreSaid(t *testing.T) {
	moduleDirs(t)
	writeFiches(t, map[string]string{"mcp.json": "A"})
	restorer := boxBackupWith(t, map[string]string{"virt.json": "B"}, etcOperation)
	mirror := restorer.onDir
	restorer.onDir = func(hostPath string) {
		mirror(hostPath)
		assert.NilError(t, os.WriteFile(keptListIn(moduleKeptDir), []byte("{not a list"), 0o600))
	}

	report, err := RestoreSystemBackup(context.Background(), restorer, &fakeUnits{}, boxRestore)
	assert.ErrorContains(t, err, "kept files")
	assert.Assert(t, slices.ContainsFunc(report.Notes, func(n string) bool {
		return strings.HasPrefix(n, "the modules of this machine could not be put back as they were")
	}), "%v", report.Notes)
}

func TestTheCopiesOfTheFichesAreFlushedWithoutTheOtherDisks(t *testing.T) {
	moduleDirs(t)
	assert.DeepEqual(t, keptSyncCommand(cloneKeptDir), []string{"sync"})
	assert.DeepEqual(t, keptSyncCommand(moduleKeptDir), []string{"sync", "-f", moduleKeptDir, cloneEtcDir})
}

// halfMirror writes what a mirror writes, then fails.
type halfMirror struct{ *fakeRestorer }

func (h halfMirror) RestoreDirectory(ctx context.Context, destination, remotePath, hostPath string) error {
	if err := h.fakeRestorer.RestoreDirectory(ctx, destination, remotePath, hostPath); err != nil {
		return err
	}

	return errors.New("the link dropped")
}

// A box step that fails, or is cut, must not leave the backup's samples to be taken for this
// machine's at the next try.
func TestABoxRestoreThatFailsLeavesTheSamplesOfThisMachine(t *testing.T) {
	moduleDirs(t)
	writeSamples(t, map[string]string{"mcp.conf.sample": "A"})
	restorer := boxBackupWith(t, nil, etcOperation)
	restorer.onDir = func(string) {
		writeSamples(t, map[string]string{"mcp.conf.sample": "B", "virt-management.conf.sample": "B"})
	}

	_, err := RestoreSystemBackup(context.Background(), halfMirror{restorer}, &fakeUnits{}, boxRestore)
	assert.ErrorContains(t, err, "the link dropped")
	assert.DeepEqual(t, samplesNow(t), map[string]string{"mcp.conf.sample": "A"})
}

func TestACutBoxRestoreLeavesTheSamplesOfThisMachineAtTheNextStart(t *testing.T) {
	moduleDirs(t)
	writeSamples(t, map[string]string{"mcp.conf.sample": "A"})
	assert.NilError(t, keepAsideIn(moduleKeptDir, append([]string{moduleFichesDir()}, moduleSamples()...)))
	// the mirror passed, then the power went
	writeSamples(t, map[string]string{"mcp.conf.sample": "B", "virt-management.conf.sample": "B"})

	assert.NilError(t, putKeptBackFrom(moduleKeptDir))
	assert.DeepEqual(t, samplesNow(t), map[string]string{"mcp.conf.sample": "A"})

	_, err := RestoreSystemBackup(context.Background(), boxBackupWith(t, nil, etcOperation), &fakeUnits{}, boxRestore)
	assert.NilError(t, err)
	assert.DeepEqual(t, samplesNow(t), map[string]string{"mcp.conf.sample": "A"})
}
