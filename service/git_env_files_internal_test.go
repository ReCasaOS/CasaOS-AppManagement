package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"gotest.tools/v3/assert"
)

// the env_files of Musikat (#285) and what must stay out of the list
const envFilesCompose = `services:
  web:
    build: .
    env_file:
      - backend/.env
      - ./.env
      - path: optional.env
        required: false
      - ${CONFIG}/app.env
      - ../outside.env
      - tracked.env
      - linked/.env
  worker:
    build: .
    env_file: worker.env
`

// envFilesTestApp is a cloned app whose compose names env_files, not deployed yet; outside
// is a folder of the box a committed link points to.
func envFilesTestApp(t *testing.T) (fake *fakeGitRuntime, work, outside string) {
	t.Helper()

	logger.LogInitConsoleOnly()
	gitAppsIn(t)
	fake = withFakeGitDocker(t)
	url, work := newTestRemote(t)
	outside = t.TempDir()
	assert.NilError(t, os.WriteFile(filepath.Join(outside, ".env.example"), []byte("SECRET_OF_THE_BOX=1\n"), 0o600))
	assert.NilError(t, os.MkdirAll(filepath.Join(work, "backend"), 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(work, "backend", "env.example"), []byte("API_KEY=\n"), 0o644))
	assert.NilError(t, os.WriteFile(filepath.Join(work, "tracked.env"), []byte("A=1\n"), 0o644))
	assert.NilError(t, os.Symlink(outside, filepath.Join(work, "linked")))
	assert.NilError(t, os.Symlink(filepath.Join(outside, ".env.example"), filepath.Join(work, ".env.example")))
	pushTestCommit(t, work, "compose.yaml", envFilesCompose)

	_, err := CreateGitApp(context.Background(), GitAppRegistration{Name: "jarvis", URL: url, Access: "none"})
	assert.NilError(t, err)
	assert.Equal(t, checkTestApp(t, "jarvis").Cloned, true)

	return fake, work, outside
}

func TestTheReviewOffersTheEnvFilesGitDoesNotTrack(t *testing.T) {
	envFilesTestApp(t)
	ctx := context.Background()

	view, err := GetGitApp(ctx, "jarvis")
	assert.NilError(t, err)
	assert.Equal(t, len(view.EnvFiles), 3, "%+v", view.EnvFiles)
	assert.Equal(t, view.EnvFiles[0].Path, "backend/.env")
	assert.Equal(t, *view.EnvFiles[0].Template, "API_KEY=\n") // env.example, as Musikat names it
	assert.Equal(t, view.EnvFiles[0].Exists, false)
	assert.Equal(t, view.EnvFiles[1].Path, "linked/.env")
	assert.Assert(t, view.EnvFiles[1].Template == nil, "a committed link never reads a file of the box")
	assert.Equal(t, view.EnvFiles[2].Path, "worker.env")
	assert.Assert(t, view.EnvTemplate == nil, "the root example is a link out of the repository")
}

func TestTheFirstDeploymentWritesTheEnvFiles(t *testing.T) {
	fake, work, outside := envFilesTestApp(t)
	ctx := context.Background()
	first := gitShell(t, work, "git rev-parse HEAD")

	// refused: not offered, out of the repository through a link, not a dotenv
	assertBadRequest(t, WriteGitEnvFiles(ctx, "jarvis", map[string]string{"tracked.env": "A=2\n"}), "not an env_file")
	assertBadRequest(t, WriteGitEnvFiles(ctx, "jarvis", map[string]string{"../outside.env": "A=2\n"}), "not an env_file")
	assert.Assert(t, WriteGitEnvFiles(ctx, "jarvis", map[string]string{"linked/.env": "A=2\n"}) != nil)
	_, err := os.Stat(filepath.Join(outside, ".env"))
	assert.Assert(t, os.IsNotExist(err), "nothing written outside the repository")
	assertBadRequest(t, WriteGitEnvFiles(ctx, "jarvis", map[string]string{"backend/.env": "A=\"unterminated\n"}), "backend/.env")

	assert.NilError(t, WriteGitEnvFiles(ctx, "jarvis", map[string]string{"backend/.env": "API_KEY=1\nTZ=Mars/Olympus\n"}))
	st, err := findGitApp(ctx, "jarvis")
	assert.NilError(t, err)
	written, err := os.ReadFile(filepath.Join(st.Dir, "backend", ".env"))
	assert.NilError(t, err)
	assert.Equal(t, string(written), "API_KEY=1\nTZ=Mars/Olympus\n")
	info, err := os.Stat(filepath.Join(st.Dir, "backend", ".env"))
	assert.NilError(t, err)
	assert.Equal(t, info.Mode().Perm(), os.FileMode(0o600))

	// a deployment that failed on a value: the file is offered again and written again
	view, err := GetGitApp(ctx, "jarvis")
	assert.NilError(t, err)
	assert.Equal(t, view.EnvFiles[0].Exists, true)
	assert.NilError(t, WriteGitEnvFiles(ctx, "jarvis", map[string]string{"backend/.env": "API_KEY=2\n"}))
	written, err = os.ReadFile(filepath.Join(st.Dir, "backend", ".env"))
	assert.NilError(t, err)
	assert.Equal(t, string(written), "API_KEY=2\n")

	// an untracked file leaves the tracked files clean: the deployment goes on
	_, err = DeployGitApp(ctx, "jarvis", "", nil)
	assert.NilError(t, err)
	st = waitForGitApp(t, "jarvis")
	assert.Equal(t, st.Deployed.Commit, first)
	assert.Assert(t, len(fake.Calls()) > 0)

	view, err = GetGitApp(ctx, "jarvis")
	assert.NilError(t, err)
	assert.Equal(t, len(view.EnvFiles), 0, "offered for the first deployment only")

	// after a deployment that succeeded, the app's settings change it
	assertBadRequest(t, WriteGitEnvFiles(ctx, "jarvis", map[string]string{"backend/.env": "API_KEY=3\n"}), "first deployment only")
}
