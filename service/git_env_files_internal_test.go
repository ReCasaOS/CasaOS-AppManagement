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
      - .git/HEAD
      - alias/tracked.env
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
	assert.NilError(t, os.Symlink(".", filepath.Join(work, "alias")))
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
	// left out too: a folder that is a link (out of the repository, or a tracked file under
	// another name), and git's own files
	assert.Equal(t, len(view.EnvFiles), 2, "%+v", view.EnvFiles)
	assert.Equal(t, view.EnvFiles[0].Path, "backend/.env")
	assert.Equal(t, *view.EnvFiles[0].Template, "API_KEY=\n") // env.example, as Musikat names it
	assert.Equal(t, view.EnvFiles[0].Exists, false)
	assert.Equal(t, view.EnvFiles[1].Path, "worker.env")
	assert.Assert(t, view.EnvTemplate == nil, "the root example is a link out of the repository")
}

// compose resolves an env_file against the first compose file's folder
func TestTheEnvFilesOfAComposeFileInAFolder(t *testing.T) {
	root := t.TempDir()
	assert.NilError(t, os.MkdirAll(filepath.Join(root, "deploy"), 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(root, "deploy", "compose.yaml"), []byte("services:\n  web:\n    image: x\n    env_file: backend/.env\n"), 0o644))
	assert.NilError(t, os.WriteFile(filepath.Join(root, ".env"), []byte("COMPOSE_FILE=deploy/compose.yaml\n"), 0o600))
	gitShell(t, root, "git init -q && git add deploy")

	files := gitEnvFiles(context.Background(), root)
	assert.Equal(t, len(files), 1, "%+v", files)
	assert.Equal(t, files[0].Path, "deploy/backend/.env")
}

func TestTheFirstDeploymentWritesTheEnvFiles(t *testing.T) {
	fake, work, outside := envFilesTestApp(t)
	ctx := context.Background()
	first := gitShell(t, work, "git rev-parse HEAD")
	deploy := func(files map[string]string) error {
		_, err := DeployGitAppWithEnvFiles(ctx, "jarvis", "", "", nil, files)
		return err
	}

	// refused before anything runs: not offered, behind a link, git's own, not a dotenv
	for _, name := range []string{"tracked.env", "../outside.env", "linked/.env", "alias/tracked.env", ".git/HEAD"} {
		assertBadRequest(t, deploy(map[string]string{name: "A=2\n"}), "not an env_file")
	}
	assertBadRequest(t, deploy(map[string]string{"backend/.env": "A=\"unterminated\n"}), "backend/.env")
	_, err := os.Stat(filepath.Join(outside, ".env"))
	assert.Assert(t, os.IsNotExist(err), "nothing written outside the repository")
	assert.DeepEqual(t, fake.Calls(), []string{})
	st, err := findGitApp(ctx, "jarvis")
	assert.NilError(t, err)
	tracked, err := os.ReadFile(filepath.Join(st.Dir, "tracked.env"))
	assert.NilError(t, err)
	assert.Equal(t, string(tracked), "A=1\n")

	// a file a failed deployment left, readable by all: offered, written again, made 0600
	assert.NilError(t, os.MkdirAll(filepath.Join(st.Dir, "backend"), 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(st.Dir, "backend", ".env"), []byte("API_KEY=0\n"), 0o644))
	view, err := GetGitApp(ctx, "jarvis")
	assert.NilError(t, err)
	assert.Equal(t, view.EnvFiles[0].Exists, true)

	// an untracked file leaves the tracked files clean: the deployment goes on
	assert.NilError(t, deploy(map[string]string{"backend/.env": "API_KEY=1\nTZ=Mars/Olympus\n"}))
	st = waitForGitApp(t, "jarvis")
	assert.Equal(t, st.Deployed.Commit, first)
	written, err := os.ReadFile(filepath.Join(st.Dir, "backend", ".env"))
	assert.NilError(t, err)
	assert.Equal(t, string(written), "API_KEY=1\nTZ=Mars/Olympus\n")
	info, err := os.Stat(filepath.Join(st.Dir, "backend", ".env"))
	assert.NilError(t, err)
	assert.Equal(t, info.Mode().Perm(), os.FileMode(0o600))

	view, err = GetGitApp(ctx, "jarvis")
	assert.NilError(t, err)
	assert.Equal(t, len(view.EnvFiles), 0, "offered for the first deployment only")

	// after a deployment that succeeded, the app's settings change it
	assertBadRequest(t, checkGitEnvFiles(ctx, st, map[string]string{"backend/.env": ""}), "first deployment only")
}
