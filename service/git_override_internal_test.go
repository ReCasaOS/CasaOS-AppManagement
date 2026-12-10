package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

const privilegedOverride = "services:\n  web:\n    privileged: true\n    volumes:\n      - /srv/music:/music\n"

func TestTheOverrideOfAnAppNotDeployedYet(t *testing.T) {
	fake, _ := clonedTestApp(t)
	ctx := context.Background()

	view, err := GetGitOverride(ctx, "jarvis")
	assert.NilError(t, err)
	assert.Equal(t, view.Path, "compose.override.yaml", "the one compose reads beside compose.yaml")
	assert.Assert(t, view.Content == nil)
	assert.Equal(t, view.Tracked, false)
	assert.Equal(t, view.Ignored, false)
	assert.DeepEqual(t, view.Sensitive, map[string][]string{})

	// refused: not YAML, not a compose file with the others
	_, err = SetGitOverride(ctx, "jarvis", "services: [", false)
	assertBadRequest(t, err, "YAML mapping")
	_, err = SetGitOverride(ctx, "jarvis", "services:\n  web:\n    ports: 8080\n", false)
	assertBadRequest(t, err, "do not load with the override")

	// a dry run says what it reaches beyond the container, and writes nothing
	view, err = SetGitOverride(ctx, "jarvis", privilegedOverride, true)
	assert.NilError(t, err)
	assert.DeepEqual(t, view.Sensitive, map[string][]string{"web": {"privileged"}})
	st, err := findGitApp(ctx, "jarvis")
	assert.NilError(t, err)
	_, err = os.Stat(filepath.Join(st.Dir, "compose.override.yaml"))
	assert.Assert(t, os.IsNotExist(err))
	entries, err := os.ReadDir(st.Dir)
	assert.NilError(t, err)
	for _, entry := range entries {
		assert.Assert(t, !strings.HasPrefix(entry.Name(), ".casaos-override"), "the checked copy is removed: %s", entry.Name())
	}

	// written for the first deployment, which reads it: nothing starts now
	view, err = SetGitOverride(ctx, "jarvis", privilegedOverride, false)
	assert.NilError(t, err)
	assert.Equal(t, view.Restarted, false)
	written, err := os.ReadFile(filepath.Join(st.Dir, "compose.override.yaml"))
	assert.NilError(t, err)
	assert.Equal(t, string(written), privilegedOverride)
	info, err := os.Stat(filepath.Join(st.Dir, "compose.override.yaml"))
	assert.NilError(t, err)
	assert.Equal(t, info.Mode().Perm(), os.FileMode(0o600))
	assert.DeepEqual(t, fake.Calls(), []string{})

	view, err = GetGitOverride(ctx, "jarvis")
	assert.NilError(t, err)
	assert.Equal(t, *view.Content, privilegedOverride)
	assert.DeepEqual(t, view.Sensitive, map[string][]string{"web": {"privileged"}})

	// COMPOSE_FILE naming it before it exists: created
	assert.NilError(t, os.Remove(filepath.Join(st.Dir, "compose.override.yaml")))
	assert.NilError(t, os.WriteFile(filepath.Join(st.Dir, ".env"), []byte("COMPOSE_FILE=compose.yaml:compose.override.yaml\n"), 0o600))
	view, err = SetGitOverride(ctx, "jarvis", privilegedOverride, false)
	assert.NilError(t, err)
	assert.Equal(t, view.Ignored, false)
	assert.DeepEqual(t, view.Sensitive, map[string][]string{"web": {"privileged"}})
	// and not deleted while COMPOSE_FILE names it, which compose would refuse
	_, err = SetGitOverride(ctx, "jarvis", "", true)
	assertBadRequest(t, err, "take it out there before deleting the file")
	// nor when COMPOSE_FILE cannot be read, a file it names being gone
	assert.NilError(t, os.WriteFile(filepath.Join(st.Dir, ".env"), []byte("COMPOSE_FILE=compose.yaml:missing.yaml:compose.override.yaml\n"), 0o600))
	_, err = SetGitOverride(ctx, "jarvis", "", true)
	assertBadRequest(t, err, "missing.yaml")
	assert.NilError(t, os.WriteFile(filepath.Join(st.Dir, ".env"), []byte("COMPOSE_FILE=compose.yaml:compose.override.yaml\n"), 0o600))

	// a build's checkout of the commit gets it, the commit having none
	worktree := t.TempDir()
	assert.NilError(t, os.WriteFile(filepath.Join(worktree, "compose.yaml"), []byte(testComposeFile), 0o644))
	assert.NilError(t, copyGitOverride(ctx, st.Dir, worktree))
	copied, err := os.ReadFile(filepath.Join(worktree, "compose.override.yaml"))
	assert.NilError(t, err)
	assert.Equal(t, string(copied), privilegedOverride)
	// a commit with its own keeps it
	assert.NilError(t, os.WriteFile(filepath.Join(worktree, "compose.override.yaml"), []byte("services: {}\n"), 0o644))
	assert.NilError(t, copyGitOverride(ctx, st.Dir, worktree))
	copied, err = os.ReadFile(filepath.Join(worktree, "compose.override.yaml"))
	assert.NilError(t, err)
	assert.Equal(t, string(copied), "services: {}\n")

	// COMPOSE_FILE naming the files without it: said, as compose leaves it out
	assert.NilError(t, os.WriteFile(filepath.Join(st.Dir, ".env"), []byte("COMPOSE_FILE=compose.yaml\n"), 0o600))
	view, err = GetGitOverride(ctx, "jarvis")
	assert.NilError(t, err)
	assert.Equal(t, view.Ignored, true)
	assert.DeepEqual(t, view.Sensitive, map[string][]string{})
}

func TestTheOverrideOfADeployedAppStartsItAgain(t *testing.T) {
	fake, work, first := deployedTestApp(t, false)
	ctx := context.Background()
	st, err := findGitApp(ctx, "jarvis")
	assert.NilError(t, err)
	file := filepath.Join(st.Dir, "compose.override.yaml")

	view, err := SetGitOverride(ctx, "jarvis", privilegedOverride, false)
	assert.NilError(t, err)
	assert.Equal(t, view.Restarted, true)
	// started on the build that runs, not built
	assert.DeepEqual(t, fake.Calls(), []string{"start " + first[:12]})

	// one it does not start with: the previous override is back, and started
	fake.calls, fake.startErrs = nil, []error{errors.New("port taken"), nil}
	_, err = SetGitOverride(ctx, "jarvis", "services:\n  web:\n    environment:\n      A: b\n", false)
	assertBadRequest(t, err, "the previous one is back: port taken")
	written, err := os.ReadFile(file)
	assert.NilError(t, err)
	assert.Equal(t, string(written), privilegedOverride)
	assert.DeepEqual(t, fake.Calls(), []string{"start " + first[:12], "start " + first[:12]})

	// a previous override larger than the editor reads is put back whole
	large := "services:\n  web:\n    environment:\n      BIG: \"" + strings.Repeat("x", gitOverrideCap) + "\"\n"
	assert.NilError(t, os.WriteFile(file, []byte(large), 0o600))
	fake.startErrs = []error{errors.New("port taken"), nil}
	_, err = SetGitOverride(ctx, "jarvis", privilegedOverride, false)
	assertBadRequest(t, err, "the previous one is back")
	written, err = os.ReadFile(file)
	assert.NilError(t, err)
	assert.Equal(t, string(written), large)
	view, err = GetGitOverride(ctx, "jarvis")
	assert.NilError(t, err)
	assert.Equal(t, len(*view.Content), len(large), "shown whole, never as no file")
	entries, err := os.ReadDir(st.Dir)
	assert.NilError(t, err)
	for _, entry := range entries {
		assert.Assert(t, !strings.Contains(entry.Name(), ".casaos-"), "no copy left behind: %s", entry.Name())
	}

	// empty: removed
	view, err = SetGitOverride(ctx, "jarvis", "\n", false)
	assert.NilError(t, err)
	assert.Assert(t, view.Content == nil)
	_, err = os.Stat(file)
	assert.Assert(t, os.IsNotExist(err))

	// the remote adds a file of that name: the next update would stop on the one kept here
	assert.NilError(t, os.WriteFile(file, []byte(privilegedOverride), 0o600))
	pushTestCommit(t, work, "compose.override.yaml", "services: {}\n")
	checkTestApp(t, "jarvis")
	_, err = DeployGitApp(ctx, "jarvis", "", nil)
	assert.NilError(t, err)
	st = waitForGitApp(t, "jarvis")
	assert.Equal(t, st.Deployed.Commit, first, "the update stopped on the file kept here")
	view, err = GetGitOverride(ctx, "jarvis")
	assert.NilError(t, err)
	assert.Equal(t, view.Upstream, true)
	assert.Equal(t, view.Tracked, false)
}

func TestATrackedOverrideIsNotWritten(t *testing.T) {
	_, work := clonedTestApp(t)
	ctx := context.Background()
	pushTestCommit(t, work, "compose.override.yaml", "services: {}\n")
	deployTestApp(t)

	view, err := GetGitOverride(ctx, "jarvis")
	assert.NilError(t, err)
	assert.Equal(t, view.Tracked, true)
	assert.Equal(t, *view.Content, "services: {}\n")

	_, err = SetGitOverride(ctx, "jarvis", privilegedOverride, false)
	assertBadRequest(t, err, "the repository tracks compose.override.yaml")
}

// A file the folder's commit tracks is the repository's: a commit that deleted it does not
// get it back in its build.
func TestATrackedOverrideIsNotCopiedIntoABuild(t *testing.T) {
	dir := t.TempDir()
	assert.NilError(t, os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(testComposeFile), 0o644))
	assert.NilError(t, os.WriteFile(filepath.Join(dir, "compose.override.yaml"), []byte(privilegedOverride), 0o644))
	gitShell(t, dir, "git init -q && git add -A")

	worktree := t.TempDir()
	assert.NilError(t, os.WriteFile(filepath.Join(worktree, "compose.yaml"), []byte(testComposeFile), 0o644))
	assert.NilError(t, copyGitOverride(context.Background(), dir, worktree))
	_, err := os.Stat(filepath.Join(worktree, "compose.override.yaml"))
	assert.Assert(t, os.IsNotExist(err))
}
