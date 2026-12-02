package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/logstore"
	"gotest.tools/v3/assert"
)

// The app started but was not confirmed healthy: it runs, the note goes.
func TestARecoveryWhoseStartIsNotConfirmedEndsItsNote(t *testing.T) {
	r := newCopyRig(t)
	assert.NilError(t, os.WriteFile(r.composeFile, []byte(r.newCompose), 0o600))
	assert.NilError(t, writeInterruptedNote(interruptedNote{App: "web", Phase: notePhaseUpdate, ComposeFiles: []string{r.composeFile}}))
	r.compose.failNext = fmt.Errorf("compose app `web` was started but %w", errUpNotConfirmed)

	RecoverInterruptedUpdates(context.Background())

	assert.Assert(t, noteOf(t, "web") == nil)
}

// A recovery that could not start the app keeps its note; a later save of the app's settings ends it.
func TestAKeptNoteIsEndedByASettingsSave(t *testing.T) {
	r := newCopyRig(t)
	assert.NilError(t, os.WriteFile(r.composeFile, []byte(r.newCompose), 0o600))
	assert.NilError(t, writeInterruptedNote(copyNote(r)))
	r.compose.createErr = errors.New("docker is down")

	RecoverInterruptedUpdates(context.Background())
	assert.Equal(t, phaseOf(t, "web"), notePhaseCopy)

	r.compose.createErr = nil
	app, err := LoadComposeAppFromConfigFile("web", r.composeFile)
	assert.NilError(t, err)
	assert.NilError(t, app.Apply(context.Background(), []byte(r.oldCompose+"# saved\n")))
	untilIdle(t, "web")

	assert.Assert(t, noteOf(t, "web") == nil)
}

// The copy phase put the files back, then could not start the app: the next start does it again,
// on the files it already put back.
func TestACopyRecoveryThatCouldNotStartRunsAgain(t *testing.T) {
	r := newCopyRig(t)
	assert.NilError(t, os.WriteFile(r.composeFile, []byte(r.newCompose), 0o600))
	assert.NilError(t, writeInterruptedNote(copyNote(r)))
	r.compose.createErr = errors.New("docker is down")

	RecoverInterruptedUpdates(context.Background())
	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)
	assert.Equal(t, phaseOf(t, "web"), notePhaseCopy)

	r.compose.createErr, r.compose.calls = nil, nil
	RecoverInterruptedUpdates(context.Background())

	assert.Assert(t, contains(r.compose.calls, "create old", "start"), "%v", r.compose.calls)
	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)
	assert.Assert(t, noteOf(t, "web") == nil)
}

// The files changed since the note was written (the owner saved others): nothing is done.
func TestACopyNoteOnFilesChangedSinceDoesNothing(t *testing.T) {
	r := newCopyRig(t)
	assert.NilError(t, os.WriteFile(r.composeFile, []byte(r.newCompose), 0o600))
	assert.NilError(t, writeInterruptedNote(copyNote(r)))
	saved := r.newCompose + "# saved by the owner\n"
	assert.NilError(t, os.WriteFile(r.composeFile, []byte(saved), 0o600))

	RecoverInterruptedUpdates(context.Background())

	assert.Equal(t, r.read(t, r.composeFile), saved)
	assert.Equal(t, len(r.compose.calls), 0, "%v", r.compose.calls)
	assert.Assert(t, noteOf(t, "web") == nil)
}

// The note names another copy than the one there now: nothing is put back.
func TestAPutBackNoteOfAnotherCopyDoesNothing(t *testing.T) {
	r, _ := updatedRig(t)
	n := putBackNote(t, r)
	n.Stamp = "20200101T000000.000Z"
	assert.NilError(t, writeInterruptedNote(n))

	RecoverInterruptedUpdates(context.Background())

	assert.Equal(t, r.read(t, r.db), "v2")
	assert.Equal(t, len(r.compose.calls), 0, "%v", r.compose.calls)
	assert.Assert(t, noteOf(t, "web") == nil)
}

// A go-back notes the image the owner leaves; its recovery tells the night, as the go-back would.
func TestAGoBackCutHalfwayTellsTheNightWhatWasLeft(t *testing.T) {
	r, updated := updatedRig(t)
	var during *interruptedNote
	r.compose.onStop = func() { during = noteOf(t, "web") }
	assert.NilError(t, updated.RestoreBeforeUpdate(context.Background()))
	assert.Assert(t, during != nil)
	assert.Assert(t, during.GoBack)
	assert.Equal(t, during.LeftFrom, "app:latest@sha256:aa")

	r2, _ := updatedRig(t)
	setRolledBackFrom("web", "")
	n := putBackNote(t, r2)
	n.GoBack, n.LeftFrom = true, "app:latest@sha256:aa"
	assert.NilError(t, writeInterruptedNote(n))

	RecoverInterruptedUpdates(context.Background())

	assert.Equal(t, rolledBackFrom(t, "web"), "app:latest@sha256:aa")
	assert.Assert(t, noteOf(t, "web") == nil)
}

// The checks a go-back makes before it stops the app are made again: a refusal touches nothing.
func TestAPutBackRecoveryRefusedByTheImageCheckTouchesNothing(t *testing.T) {
	r, _ := updatedRig(t)
	r.daemon.containers = append(r.daemon.containers, aContainer("other", "app", "sha256:new"))
	assert.NilError(t, writeInterruptedNote(putBackNote(t, r)))

	RecoverInterruptedUpdates(context.Background())

	assert.Equal(t, r.read(t, r.db), "v2")
	assert.Equal(t, len(r.compose.calls), 0, "%v", r.compose.calls)
	assert.Equal(t, phaseOf(t, "web"), notePhasePutBack)
}

// An update is refused while the note of an interrupted one is there, and the note is kept.
func TestAnUpdateIsRefusedWhileANoteIsThere(t *testing.T) {
	r := newCopyRig(t)
	assert.NilError(t, writeInterruptedNote(interruptedNote{App: "web", Phase: notePhaseUpdate, ComposeFiles: []string{r.composeFile}}))

	err := r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired)

	assert.Assert(t, errors.Is(err, ErrInterruptedUpdate), "%v", err)
	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)
	assert.Equal(t, len(r.compose.calls), 0, "%v", r.compose.calls)
	assert.Equal(t, phaseOf(t, "web"), notePhaseUpdate)
}

func TestAnUninstallEndsTheNote(t *testing.T) {
	r := newCopyRig(t)
	assert.NilError(t, writeInterruptedNote(interruptedNote{App: "web", Phase: notePhaseUpdate, ComposeFiles: []string{r.composeFile}}))

	forgetBeforeUpdate(context.Background(), r.daemon, "web")

	assert.Assert(t, noteOf(t, "web") == nil)
}

// A put back after a failed update is told as an interrupted update, a go-back as a go-back.
func TestARecoveredPutBackIsToldAsWhatItWas(t *testing.T) {
	for kind, goBack := range map[string]bool{"brought-back-after-interrupted-update": false, "brought-back-after-interrupted-go-back": true} {
		t.Run(kind, func(t *testing.T) {
			r, _ := updatedRig(t)
			store := openLogs(t)
			n := putBackNote(t, r)
			n.GoBack = goBack
			assert.NilError(t, writeInterruptedNote(n))

			RecoverInterruptedUpdates(context.Background())

			events, err := store.Events(logstore.EventQuery{Apps: []string{"web"}, Kinds: []string{kind}})
			assert.NilError(t, err)
			assert.Equal(t, len(events), 1, kind)
		})
	}
}

// A put-back note whose copy no longer passes its check refuses updates, and says the way out:
// once the copy is deleted the note goes with it, and the update goes on.
func TestDeletingTheCopyEndsAPutBackNoteItCannotReplay(t *testing.T) {
	r, updated := updatedRig(t)
	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.NilError(t, writeInterruptedNote(putBackNote(t, r)))
	assert.NilError(t, os.WriteFile(filepath.Join(beforeUpdateDir("web"), m.Files[0].Copy), []byte(r.newCompose+"# edited\n"), 0o600))
	RecoverInterruptedUpdates(context.Background())
	assert.Equal(t, phaseOf(t, "web"), notePhasePutBack)

	err = updated.pullAndApply(context.Background(), []byte(r.newCompose+"# again\n"), nil, true, copyRequired)
	assert.Assert(t, errors.Is(err, ErrInterruptedUpdate), "%v", err)
	assert.ErrorContains(t, err, "delete its copy before the update")

	assert.NilError(t, DropBeforeUpdateCopy(context.Background(), "web"))
	assert.Assert(t, noteOf(t, "web") == nil)

	assert.NilError(t, updated.pullAndApply(context.Background(), []byte(r.newCompose+"# again\n"), nil, true, copyRequired))
}
