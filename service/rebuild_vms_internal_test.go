package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var twoHeld = []heldVM{{Name: "aa11", Title: "Debian"}, {Name: "bb22", Title: "Windows 11"}}

// vmCommand is a fake VM module: it records where it was sent and answers out, err.
type vmCommand struct {
	dirs []string
	out  string
	err  error
	wait bool
}

func (c *vmCommand) run(ctx context.Context, dir string) ([]byte, error) {
	c.dirs = append(c.dirs, dir)
	if c.wait {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	return []byte(c.out), c.err
}

// vmsFixture is a rebuild whose box backup names the virt module and these VMs.
func vmsFixture(t *testing.T, held ...heldVM) (*rebuildFixture, *fakeAssistant, *vmCommand) {
	t.Helper()
	f, a := modulesFixture(t, "virt")
	vmDirs(t)
	c := &vmCommand{}
	f.vms, f.Rebuilder.VMCommand = held, c.run

	return f, a, c
}

func vmStates(f *rebuildFixture) map[string]string {
	states := map[string]string{}
	for _, vm := range f.job().VMs {
		states[vm.Name] = vm.State
	}

	return states
}

const fourStates = `2026-12-06T20:53:40.101Z	info	connected to libvirt	{"socket": "/run/libvirt/libvirt-sock"}
{"vms":[{"name":"aa11","title":"Debian","state":"restored","notes":["the shared folder /DATA/Media is not on this machine"]},{"name":"bb22","title":"Windows 11","state":"missing_disk","detail":"/DATA/VM/bb22.qcow2"},{"name":"cc33","title":"Old","state":"present"},{"name":"dd44","title":"Odd","state":"refused","detail":"unsupported machine type"}]}

`

func TestRebuildPutsTheVMsBackAfterTheModules(t *testing.T) {
	f, a, c := vmsFixture(t, twoHeld...)
	a.onStart = func(string, string) { assert.Empty(t, c.dirs, "the VMs were put back before the module was installed") }
	c.out = `{"vms":[{"name":"aa11","title":"Debian","state":"restored"},{"name":"bb22","title":"Windows 11","state":"restored"}]}`
	require.NoError(t, f.start())

	assert.Equal(t, []string{"install virt"}, a.starts)
	assert.Equal(t, []string{vmHandoffDir}, c.dirs)
	assert.Equal(t, map[string]string{"aa11": RebuildVMRestored, "bb22": RebuildVMRestored}, vmStates(f))
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
}

func TestEveryStateOfTheCommandEntersTheJob(t *testing.T) {
	f, _, c := vmsFixture(t, heldVM{Name: "aa11", Title: "Debian"}, heldVM{Name: "bb22", Title: "Windows 11"}, heldVM{Name: "cc33", Title: "Old"}, heldVM{Name: "dd44", Title: "Odd"}, heldVM{Name: "ee55", Title: "Unnamed"})
	c.out = fourStates
	require.NoError(t, f.start())

	assert.Equal(t, []RebuildVM{
		{Name: "aa11", Title: "Debian", State: RebuildVMRestored, Notes: []string{"the shared folder /DATA/Media is not on this machine"}},
		{Name: "bb22", Title: "Windows 11", State: RebuildVMMissingDisk, Detail: "/DATA/VM/bb22.qcow2"},
		{Name: "cc33", Title: "Old", State: RebuildVMPresent},
		{Name: "dd44", Title: "Odd", State: RebuildVMRefused, Detail: "unsupported machine type"},
		{Name: "ee55", Title: "Unnamed", State: RebuildVMNotRestored, Detail: "the VM module said nothing of it"},
	}, f.job().VMs)
}

func TestWithoutTheVMModuleNoCommandRuns(t *testing.T) {
	f, a, c := vmsFixture(t, twoHeld...)
	a.script["install virt"] = []moduleRun{refusedRun("catalogue")}
	require.NoError(t, f.start())

	assert.Empty(t, c.dirs)
	assert.Equal(t, RebuildVM{Name: "aa11", Title: "Debian", State: RebuildVMNotRestored, Detail: "the VM module could not be installed"}, f.job().VMs[0])
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
}

func TestACommandThatAnswersNothingReadableLeavesTheVMsNotRestored(t *testing.T) {
	for _, out := range []string{"", "\n\n", "libvirt said hello", `{"vms":"no"}`} {
		f, _, c := vmsFixture(t, twoHeld...)
		c.out = out
		require.NoError(t, f.start())

		assert.Equal(t, map[string]string{"aa11": RebuildVMNotRestored, "bb22": RebuildVMNotRestored}, vmStates(f), out)
		assert.Equal(t, "the VM module gave no answer that can be read", f.job().VMs[0].Detail, out)
		assert.Equal(t, RebuildPhaseReport, f.job().Phase)
	}
}

func TestAFailingCommandNeverFailsTheRebuild(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{&exec.Error{Name: vmCommandPath, Err: exec.ErrNotFound}, "the VM module is not installed"},
		{os.ErrNotExist, "the VM module is not installed"},
		{errors.New("boom"), "the VM module could not put the machines back: boom"},
	} {
		f, _, command := vmsFixture(t, twoHeld...)
		command.err = c.err
		require.NoError(t, f.start())

		assert.Equal(t, RebuildVMNotRestored, f.job().VMs[1].State)
		assert.Equal(t, c.want, f.job().VMs[1].Detail)
		assert.Equal(t, RebuildPhaseReport, f.job().Phase)
	}
}

func TestAnOldModuleIsSaidTooOld(t *testing.T) {
	// a version without the flag refuses it, as any Go program does: status 2
	assert.Equal(t, "the VM module is too old to put machines back: update it from the Modules window", vmCommandFailure(context.Background(), exitError(t, 2)))
	assert.Equal(t, "the VM module could not read the definitions or reach libvirt", vmCommandFailure(context.Background(), exitError(t, 1)))
}

func exitError(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)

	return err
}

func TestACommandOverItsLimitIsCut(t *testing.T) {
	was := vmRestoreLimit
	vmRestoreLimit = 5 * time.Millisecond
	t.Cleanup(func() { vmRestoreLimit = was })
	f, _, c := vmsFixture(t, twoHeld...)
	c.wait = true
	require.NoError(t, f.start())

	assert.Equal(t, "the VM module took too long to put the machines back", f.job().VMs[0].Detail)
	assert.Equal(t, RebuildPhaseReport, f.job().Phase)
}

func TestStopBeforeTheVMsSkipsThem(t *testing.T) {
	f, _, c := vmsFixture(t, twoHeld...)
	f.onApp = func(string) { _ = AbortRebuild() }
	require.NoError(t, f.start())

	assert.Empty(t, c.dirs)
	assert.Equal(t, map[string]string{"aa11": RebuildVMSkipped, "bb22": RebuildVMSkipped}, vmStates(f))
}

func TestResumeRunsTheCommandAgain(t *testing.T) {
	f, _, c := vmsFixture(t)
	writeFiches(t, map[string]string{"virt.json": `{}`})
	require.NoError(t, saveRebuild(&Rebuild{Destination: "nas", BoxStamp: "box", BoxDone: true, Phase: RebuildPhaseReport, Apps: []RebuildApp{}, VMs: []RebuildVM{
		{Name: "aa11", Title: "Debian", State: RebuildVMRestored},
		{Name: "bb22", Title: "Windows 11", State: RebuildVMMissingDisk, Detail: "/DATA/VM/bb22.qcow2"},
		{Name: "cc33", Title: "Old", State: RebuildVMNotRestored, Detail: "x"},
		{Name: "dd44", Title: "Odd", State: RebuildVMSkipped},
	}}))
	c.out = `{"vms":[{"name":"aa11","state":"present"},{"name":"bb22","state":"restored"},{"name":"cc33","state":"restored"},{"name":"dd44","state":"refused","detail":"no"}]}`
	require.NoError(t, f.Resume())

	assert.Len(t, c.dirs, 1)
	assert.Equal(t, map[string]string{"aa11": RebuildVMRestored, "bb22": RebuildVMRestored, "cc33": RebuildVMRestored, "dd44": RebuildVMRefused}, vmStates(f))
	assert.Equal(t, "Windows 11", f.job().VMs[1].Title, "a title the command leaves out is kept")
}

func TestTheVMsOfTheBoxRestoreEnterTheJob(t *testing.T) {
	assert.Equal(t, []RebuildVM{{Name: "aa11", Title: "Debian", State: RebuildVMRestored}, {Name: "bb22", Title: "Windows 11", State: RebuildVMTodo}},
		mergeVMs([]RebuildVM{{Name: "aa11", Title: "Debian", State: RebuildVMRestored}}, []heldVM{{Name: "bb22", Title: "Windows 11"}, {Name: "aa11", Title: "Renamed"}, {Name: "../x"}}))
}

func TestClosingRemovesTheHandOver(t *testing.T) {
	lister, destinations := closingBox(t)
	vmDirs(t)
	writeVMCopy(t, vmHandoffDir, backupIndex)

	_, err := CloseRebuild(lister, destinations)
	require.NoError(t, err)
	_, err = os.Stat(vmHandoffDir)
	assert.True(t, os.IsNotExist(err), "the definitions of the old box stay in the data folder")
}

func TestARebuildWithoutVMsAsksTheModuleNothing(t *testing.T) {
	f, _, c := vmsFixture(t)
	require.NoError(t, f.start())

	assert.Empty(t, c.dirs)
	assert.Empty(t, f.job().VMs)
}
