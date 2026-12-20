package service

import (
	"context"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

// a stack written for `docker compose --env-file`: anchors, an env_file, a variable the .env
// must give, and one with a default
const stackWithEnv = `name: vecto
x-php: &php
  image: ${IMAGE:-vecto}-php:latest
  env_file:
    - .env
  environment:
    DB_HOST: db
services:
  app:
    <<: *php
  queue:
    <<: *php
    deploy:
      replicas: ${FILES:-4}
  db:
    image: mariadb:11
    environment:
      MARIADB_PASSWORD: ${DB_PASSWORD:?DB_PASSWORD is missing}
    ports:
      - "${DB_PORT}:3306"
`

func TestTheEnvSentWithTheComposeIsTakenOut(t *testing.T) {
	text := stackWithEnv + "x-casaos-env: |\n  DB_PASSWORD=secret\n  DB_PORT=13306\n"
	compose, env, err := SplitInstallEnv([]byte(text))
	assert.NilError(t, err)
	assert.Equal(t, string(env), "DB_PASSWORD=secret\nDB_PORT=13306\n")
	assert.Assert(t, !strings.Contains(string(compose), "x-casaos-env"))
	assert.Assert(t, !strings.Contains(string(compose), "secret"))
	// the anchors survive the cut
	assert.Assert(t, strings.Contains(string(compose), "&php"), string(compose))

	// no .env: the text as it came, byte for byte
	compose, env, err = SplitInstallEnv([]byte(stackWithEnv))
	assert.NilError(t, err)
	assert.Assert(t, env == nil)
	assert.Equal(t, string(compose), stackWithEnv)

	_, _, err = SplitInstallEnv([]byte(stackWithEnv + "x-casaos-env:\n  DB_PASSWORD: secret\n"))
	assert.ErrorContains(t, err, "x-casaos-env must be the text of a .env file")
}

func TestAComposeInstalledWithItsEnvIsCheckedResolvedAndKeptAsWritten(t *testing.T) {
	env := []byte("DB_PASSWORD=secret\nDB_PORT=13306\n")
	resolved, kept, err := NewComposeAppWithEnv([]byte(stackWithEnv), env)
	assert.NilError(t, err)

	// resolved: the .env's values, the env_file read, the defaults applied
	db := resolved.Services["db"]
	assert.Equal(t, *db.Environment["MARIADB_PASSWORD"], "secret")
	assert.Equal(t, db.Ports[0].Published, "13306")
	assert.Equal(t, *resolved.Services["app"].Environment["DB_PASSWORD"], "secret") // from env_file: .env
	assert.Equal(t, *resolved.Services["queue"].Deploy.Replicas, 4)
	assert.Equal(t, resolved.Services["app"].Image, "vecto-php:latest")

	// kept: what is written beside the .env still names its keys, and has no secret in it
	text, err := GenerateYAMLFromComposeApp(*kept)
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(string(text), "${DB_PASSWORD:?DB_PASSWORD is missing}"), string(text))
	assert.Assert(t, strings.Contains(string(text), "${DB_PORT}"), string(text))
	assert.Assert(t, !strings.Contains(string(text), "secret"), string(text))
	// a variable the .env does not define takes its default
	assert.Equal(t, *kept.Services["queue"].Deploy.Replicas, 4)
	assert.Equal(t, kept.Name, "vecto")
}

func TestAnEnvThatMissesAKeyOrSetsOneOfCasaOSIsRefused(t *testing.T) {
	_, _, err := NewComposeAppWithEnv([]byte(stackWithEnv), []byte("DB_PORT=13306\n"))
	assert.ErrorContains(t, err, "DB_PASSWORD is missing")

	_, _, err = NewComposeAppWithEnv([]byte(stackWithEnv), []byte("DB_PASSWORD=x\nDB_PORT=1\nTZ=Europe/Paris\n"))
	assert.ErrorContains(t, err, "TZ is set by CasaOS")
}

// COMPOSE_PROFILES in the .env chooses what runs, and the file written keeps every service with its
// profiles: turning a profile on later in the .env is then enough, nothing has to be installed again
func TestComposeProfilesInTheEnvChooseWhatRunsAndTheFileKeepsEveryService(t *testing.T) {
	const stack = `name: vecto
services:
  web:
    image: nginx
  engine:
    profiles: ["engine"]
    image: vecto-engine
  proxy:
    profiles: ["tls"]
    image: caddy:2
`
	for env, running := range map[string][]string{
		"A=1\n":                         {"web"},
		"COMPOSE_PROFILES=engine\n":     {"engine", "web"},
		"COMPOSE_PROFILES=engine,tls\n": {"engine", "proxy", "web"},
	} {
		resolved, kept, err := NewComposeAppWithEnv([]byte(stack), []byte(env))
		assert.NilError(t, err)
		assert.DeepEqual(t, sortedServiceNames(resolved.Services), running) // what the checks look at
		assert.DeepEqual(t, sortedServiceNames(kept.Services), []string{"engine", "proxy", "web"})

		// what is written, and what docker compose then runs from it with that .env
		text, err := GenerateYAMLFromComposeApp(*kept)
		assert.NilError(t, err)
		dir := t.TempDir()
		file := filepath.Join(dir, "docker-compose.yml")
		assert.NilError(t, os.WriteFile(file, text, 0o600))
		assert.NilError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o600))
		runtime, err := LoadComposeAppFromConfigFile("vecto", file)
		assert.NilError(t, err)
		assert.DeepEqual(t, sortedServiceNames(runtime.Services), running)
	}
}

// the editing view and a save keep a service behind a profile that is off: an engine did not
// show in the editor, and the first save, update or refresh took it out of the file
func TestAServiceBehindAProfileThatIsOffSurvivesEditingAndSaving(t *testing.T) {
	const stack = `name: vecto
services:
  web:
    image: nginx
  proxy:
    profiles: ["tls"]
    image: caddy:2
`
	dir := t.TempDir()
	file := filepath.Join(dir, "docker-compose.yml")
	assert.NilError(t, os.WriteFile(file, []byte(stack), 0o600))

	editing, err := LoadComposeAppForEditing("vecto", file, nil)
	assert.NilError(t, err)
	assert.DeepEqual(t, sortedServiceNames(editing.Services), []string{"proxy", "web"})

	saved, err := ComposeAppFromSettingsYAML([]byte(stack), nil, nil)
	assert.NilError(t, err)
	assert.DeepEqual(t, sortedServiceNames(saved.Services), []string{"proxy", "web"})
	text, err := GenerateYAMLFromComposeApp(*saved)
	assert.NilError(t, err)
	assert.Assert(t, strings.Contains(string(text), "tls"), string(text)) // its profile too
}

// the ports of a service behind a profile that is off are no conflict: a proxy that is not
// installed here does not take 80 and 443
func TestThePortsOfAServiceBehindAProfileThatIsOffAreNoConflict(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NilError(t, err)
	t.Cleanup(func() { listener.Close() })
	busy := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)

	// the text of a save: every profile, as the settings parse reads it
	app, err := ComposeAppFromSettingsYAML([]byte(`name: p
services:
  web:
    image: nginx
  proxy:
    image: caddy
    profiles: ["tls"]
    ports:
      - "`+busy+`:80"
`), nil, nil)
	assert.NilError(t, err)

	off, err := app.GetPortsInUseFor(nil)
	assert.NilError(t, err)
	assert.Assert(t, off == nil, "a profile that is off")

	on, err := app.GetPortsInUseFor([]string{"tls"})
	assert.NilError(t, err)
	assert.Assert(t, on != nil && len(*on.PortsInUse.TCP) == 1)

	all, err := app.GetPortsInUseFor([]string{"*"})
	assert.NilError(t, err)
	assert.Assert(t, all != nil)
}

// a service started by systemd has no HOME: ${HOME} is still the user's home, as for docker compose
func TestHomeIsTheUsersHomeWhenTheProcessHasNone(t *testing.T) {
	if old, ok := os.LookupEnv("HOME"); ok {
		t.Cleanup(func() { os.Setenv("HOME", old) })
	}
	os.Unsetenv("HOME")
	const stack = `name: w
services:
  w:
    image: containrrr/watchtower
    volumes:
      - ${HOME}/.docker/config.json:/config.json:ro
`
	app, err := NewComposeAppFromYAML([]byte(stack), false, true)
	assert.NilError(t, err)
	home, err := userHome()
	assert.NilError(t, err)
	assert.Equal(t, app.Services["w"].Volumes[0].Source, home+"/.docker/config.json")
	assert.Assert(t, !strings.Contains(app.Services["w"].Volumes[0].Source, "$"))
}

func TestAVolumeBehindAVariableWithNoValueSaysSo(t *testing.T) {
	_, _, err := NewComposeAppWithEnv([]byte(`name: w
services:
  w:
    image: alpine
    volumes:
      - ${NOT_DEFINED}/data:/data
`), []byte("A=1\n"))
	assert.ErrorContains(t, err, "the variable NOT_DEFINED has no value: define it in the .env")
}

// A service with both build: and image: (what a CI that pushes the image writes) has nothing to
// build it from once installed here: its image is pulled when it is not on this box, and left
// alone when it is.
func TestABuiltServiceWhoseImageIsNotHereIsPulled(t *testing.T) {
	saved := imageIsHere
	t.Cleanup(func() { imageIsHere = saved })
	present := map[string]bool{}
	imageIsHere = func(_ context.Context, _ engine.Engine, image string) bool { return present[image] }

	app, err := NewComposeAppFromYAML([]byte(`name: stack
services:
  built:
    build: .
    image: registry.example.org/app-php:latest
  buildonly:
    build: .
  pulled:
    image: redis:7
`), false, true)
	assert.NilError(t, err)

	assert.DeepEqual(t, pullServiceNames(context.Background(), engine.Docker, app.Services), []string{"built", "pulled"})

	present["registry.example.org/app-php:latest"] = true // built on this box, or pulled before
	assert.DeepEqual(t, pullServiceNames(context.Background(), engine.Docker, app.Services), []string{"pulled"})
	// the check of updates still leaves a built service out
	assert.DeepEqual(t, pulledServiceNames(app.Services), []string{"pulled"})
}
