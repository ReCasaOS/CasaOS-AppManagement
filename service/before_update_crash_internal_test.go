package service

import (
	"context"
	"errors"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"
	"gotest.tools/v3/assert"
)

func noteOf(t *testing.T, app string) *interruptedNote {
	t.Helper()
	n, err := readInterruptedNote(app)
	assert.NilError(t, err)
	return n
}

func phaseOf(t *testing.T, app string) string {
	t.Helper()
	if n := noteOf(t, app); n != nil {
		return n.Phase
	}
	return ""
}

// copyNote is the note an update of the rig writes as its copy starts: the update's own
// compose file and .env already on disk, the old ones kept.
func copyNote(r copyRig) interruptedNote {
	env := r.app.EnvFile()
	return interruptedNote{
		App: "web", Phase: notePhaseCopy, ComposeFiles: []string{r.composeFile},
		Files:  map[string][]byte{r.composeFile: []byte(r.oldCompose), env: []byte("OLD=1\n")},
		Images: map[string]string{"app": "sha256:old"},
		Sums:   sumsOnDisk([]string{r.composeFile, env}),
	}
}

// putBackNote is the note of a put back of the app's copy as it is now.
func putBackNote(t *testing.T, r copyRig) interruptedNote {
	t.Helper()
	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, m != nil)
	return interruptedNote{App: "web", Phase: notePhasePutBack, ComposeFiles: []string{r.composeFile}, Stamp: m.Stamp}
}

func contains(calls []string, want ...string) bool {
	for _, w := range want {
		if !slices.Contains(calls, w) {
			return false
		}
	}
	return true
}

// Stopped while the copy was taken: the compose file and .env as they were before the update
// go back, the old version starts on its untouched data, the half-made copy goes.
func TestAnUpdateCutDuringItsCopyBringsTheOldVersionBack(t *testing.T) {
	r := newCopyRig(t)
	env := r.app.EnvFile()
	assert.NilError(t, os.WriteFile(r.composeFile, []byte(r.newCompose), 0o600))
	assert.NilError(t, os.WriteFile(env, []byte("NEW=1\n"), 0o600))
	assert.NilError(t, writeInterruptedNote(copyNote(r)))
	half := filepath.Join(BeforeUpdateRoot, "web.new", "data", "0")
	assert.NilError(t, os.MkdirAll(half, 0o700))

	RecoverInterruptedUpdates(context.Background())

	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)
	assert.Equal(t, r.read(t, env), "OLD=1\n")
	assert.Equal(t, r.read(t, r.db), "v1")
	assert.Assert(t, contains(r.compose.calls, "create old", "start"), "%v", r.compose.calls)
	assert.Assert(t, !contains(r.compose.calls, "create next"), "%v", r.compose.calls)
	assert.Equal(t, r.daemon.tags["app:latest"], "sha256:old")
	assert.Assert(t, noteOf(t, "web") == nil)
	_, err := os.Stat(filepath.Join(BeforeUpdateRoot, "web.new"))
	assert.Assert(t, errors.Is(err, os.ErrNotExist), "%v", err)
}

// Stopped once the copy was complete: the app starts as its compose file now is, the copy stays.
func TestAnUpdateCutAfterItsCopyStartsTheAppAsItIs(t *testing.T) {
	r := newCopyRig(t)
	_, err := takeBeforeUpdateCopy(context.Background(), r.daemon, r.app, []BackupEntry{{Kind: BackupKindBind, Path: filepath.Dir(r.db)}}, nil, "", "", nil, false, "")
	assert.NilError(t, err)
	assert.NilError(t, os.WriteFile(r.composeFile, []byte(r.newCompose), 0o600))
	assert.NilError(t, writeInterruptedNote(interruptedNote{App: "web", Phase: notePhaseUpdate, ComposeFiles: []string{r.composeFile}}))

	RecoverInterruptedUpdates(context.Background())

	assert.Equal(t, r.read(t, r.composeFile), r.newCompose)
	assert.Assert(t, contains(r.compose.calls, "create next", "start"), "%v", r.compose.calls)
	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, m != nil, "the copy is gone")
	assert.Assert(t, noteOf(t, "web") == nil)
}

// Stopped while a put back ran: it runs again from the copy, then the old version starts.
func TestAPutBackCutHalfwayRunsAgain(t *testing.T) {
	r, _ := updatedRig(t)
	assert.NilError(t, writeInterruptedNote(putBackNote(t, r)))

	RecoverInterruptedUpdates(context.Background())

	assert.Equal(t, r.read(t, r.db), "v1")
	assert.Equal(t, r.read(t, r.composeFile), r.oldCompose)
	assert.Assert(t, contains(r.compose.calls, "create old", "start"), "%v", r.compose.calls)
	assert.Equal(t, r.daemon.tags["app:latest"], "sha256:old")
	assert.Assert(t, noteOf(t, "web") == nil)
}

// A copy that no longer passes its check is not used: nothing is written or started, the note stays.
func TestAPutBackCutOnACopyThatChangedTouchesNothing(t *testing.T) {
	r, _ := updatedRig(t)
	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.NilError(t, writeInterruptedNote(putBackNote(t, r)))
	assert.NilError(t, os.WriteFile(filepath.Join(beforeUpdateDir("web"), m.Files[0].Copy), []byte(r.newCompose+"# edited\n"), 0o600))

	RecoverInterruptedUpdates(context.Background())

	assert.Equal(t, r.read(t, r.db), "v2")
	assert.Equal(t, r.read(t, r.composeFile), r.newCompose)
	assert.Equal(t, len(r.compose.calls), 0, "%v", r.compose.calls)
	assert.Equal(t, phaseOf(t, "web"), notePhasePutBack)
}

// Docker not answering yet: the note stays, the next start tries again.
func TestARecoveryWithoutDockerKeepsTheNote(t *testing.T) {
	r := newCopyRig(t)
	assert.NilError(t, writeInterruptedNote(interruptedNote{App: "web", Phase: notePhaseUpdate, ComposeFiles: []string{r.composeFile}}))
	applyDocker = func(engine.Engine) (api.Compose, client.APIClient, error) {
		return nil, nil, errors.New("docker is down")
	}

	RecoverInterruptedUpdates(context.Background())

	assert.Equal(t, phaseOf(t, "web"), notePhaseUpdate)
}

// The note says where the flow stands while it runs, and is gone once it ends either way.
func TestAnUpdateWritesItsNoteAndErasesIt(t *testing.T) {
	for _, failing := range []bool{false, true} {
		r := newCopyRig(t)
		if failing {
			r.compose.failNext = errors.New("the new version would not start")
		}
		seen := []string{}
		var before *interruptedNote
		r.compose.onStop = func() {
			seen = append(seen, phaseOf(t, "web"))
			if before == nil {
				before = noteOf(t, "web")
			}
		}
		wasNext := r.compose.onNext
		r.compose.onNext = func() { seen = append(seen, phaseOf(t, "web")); wasNext() }

		_ = r.app.pullAndApply(context.Background(), []byte(r.newCompose), nil, true, copyRequired)

		want := []string{notePhaseCopy, notePhaseUpdate}
		if failing {
			want = append(want, notePhasePutBack)
		}
		assert.DeepEqual(t, seen, want)
		// the compose file the update had already written is not the one kept
		assert.Assert(t, before != nil)
		assert.Equal(t, string(before.Files[r.composeFile]), r.oldCompose)
		assert.Assert(t, noteOf(t, "web") == nil, "failing %v", failing)
	}
}

func TestAGoBackWritesItsNoteAndErasesIt(t *testing.T) {
	r, updated := updatedRig(t)
	seen := []string{}
	r.compose.onStop = func() { seen = append(seen, phaseOf(t, "web")) }

	assert.NilError(t, updated.RestoreBeforeUpdate(context.Background()))

	assert.DeepEqual(t, seen, []string{notePhasePutBack})
	assert.Assert(t, noteOf(t, "web") == nil)
}
