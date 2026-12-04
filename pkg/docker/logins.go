package docker

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strings"
	"sync"

	cliconfig "github.com/docker/cli/cli/config"
	"github.com/docker/cli/cli/config/configfile"
	"github.com/docker/cli/cli/config/types"
	"github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/client"
)

// HubServer is the name `docker login` files Docker Hub under: the address of its first API.
const HubServer = "https://index.docker.io/v1/"

var (
	// ErrLoginInvalid is a login the box refuses before it asks the registry; its text says what.
	ErrLoginInvalid = errors.New("the login is refused")
	// ErrLoginHelper is a Docker config that keeps its logins in a credential helper: they are not in the file.
	ErrLoginHelper = errors.New("this box keeps its registry logins in a Docker credential helper: use docker login")
	// ErrNoLogin is a registry the box has no login for.
	ErrNoLogin = errors.New("no login for this registry")

	// one change of the file at a time: each reads it whole and writes it whole
	loginsMu sync.Mutex

	registryHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?$`)
)

type invalidLogin string

func (i invalidLogin) Error() string        { return string(i) }
func (i invalidLogin) Is(target error) bool { return target == ErrLoginInvalid }

// Login is a registry the box has a login for. The password never leaves the file.
type Login struct {
	Server   string `json:"server"`
	Username string `json:"username"`
}

// LoginServer is the name a login is filed under, from what a person types for a registry:
// its host and port, without scheme or path, or HubServer for Docker Hub ("", docker.io).
func LoginServer(typed string) (string, error) {
	host := strings.ToLower(strings.TrimSpace(typed))
	if host == HubServer {
		return HubServer, nil
	}
	host = strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	host, _, _ = strings.Cut(host, "/")
	switch host {
	case "", "docker.io", "index.docker.io", "registry-1.docker.io", "hub.docker.com":
		return HubServer, nil
	}
	if len(host) > 255 || !registryHost.MatchString(host) {
		return "", invalidLogin("the address of the registry is its name, with its port when it has one: ghcr.io, registry.example.org:5000")
	}
	return host, nil
}

// loginFile is Docker's config for the user this process runs as, the one `docker login` writes
// for root: ~/.docker/config.json, or $DOCKER_CONFIG. A file that is not there yet is an empty one.
// A config that keeps its logins in a credential helper is not one to write to.
func loginFile() (*configfile.ConfigFile, error) {
	file, err := cliconfig.Load(cliconfig.Dir())
	if err != nil {
		return nil, err
	}
	if file.CredentialsStore != "" || len(file.CredentialHelpers) > 0 {
		return nil, ErrLoginHelper
	}
	return file, nil
}

// Logins lists the registries the box has a login for in that file, by name. A config that keeps
// its logins in a credential helper has none there: the list is empty, and a change says why.
func Logins() ([]Login, error) {
	file, err := loginFile()
	if errors.Is(err, ErrLoginHelper) {
		return []Login{}, nil
	}
	if err != nil {
		return nil, err
	}
	logins := make([]Login, 0, len(file.AuthConfigs))
	for server, auth := range file.AuthConfigs {
		logins = append(logins, Login{Server: server, Username: auth.Username})
	}
	sort.Slice(logins, func(i, j int) bool { return logins[i].Server < logins[j].Server })
	return logins, nil
}

// checkLogin asks the Docker daemon to sign in to the registry: the daemon is what pulls, with
// its own rules (the registries it takes over plain HTTP, its proxy). Replaced in tests.
var checkLogin = func(ctx context.Context, server, username, password string) error {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return err
	}
	defer cli.Close()
	_, err = cli.RegistryLogin(ctx, registry.AuthConfig{Username: username, Password: password, ServerAddress: server})
	return err
}

// SaveLogin signs in to a registry and, when the registry takes the login, files it where
// `docker login` would: every pull, update check and build reads it from there, at once. A
// login the box already has for that registry is replaced. The user name and the password are
// kept as typed, never an identity token: the update check signs in with them itself.
func SaveLogin(ctx context.Context, typed, username, password string) (Login, error) {
	server, err := LoginServer(typed)
	if err != nil {
		return Login{}, err
	}
	username = strings.TrimSpace(username)
	plain := func(s string) bool { return !strings.ContainsAny(s, "\r\n\x00") }
	switch {
	case username == "" || len(username) > 255 || !plain(username) || strings.Contains(username, ":"):
		return Login{}, invalidLogin("the user name is missing, or holds a colon or a line break")
	case password == "" || len(password) > 4096 || !plain(password):
		return Login{}, invalidLogin("the password or token is missing, or holds a line break")
	}
	if _, err := loginFile(); err != nil {
		return Login{}, err
	}
	if err := checkLogin(ctx, server, username, password); err != nil {
		// the daemon's words: they name the registry and why, never the password
		return Login{}, invalidLogin("the registry refused the login: " + err.Error())
	}
	loginsMu.Lock()
	defer loginsMu.Unlock()
	file, err := loginFile()
	if err != nil {
		return Login{}, err
	}
	file.AuthConfigs[server] = types.AuthConfig{Username: username, Password: password, ServerAddress: server}
	if err := file.Save(); err != nil {
		return Login{}, err
	}
	return Login{Server: server, Username: username}, nil
}

// DeleteLogin forgets the login of a registry, named as Logins names it.
func DeleteLogin(server string) error {
	loginsMu.Lock()
	defer loginsMu.Unlock()
	file, err := loginFile()
	if err != nil {
		return err
	}
	if _, ok := file.AuthConfigs[server]; !ok {
		return ErrNoLogin
	}
	delete(file.AuthConfigs, server)
	return file.Save()
}
