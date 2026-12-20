// Package engine names the container engines of the box and is the one place that
// creates their clients. Docker is the engine everything goes to; Podman, through its
// Docker-compatible API, is only seen so far.
package engine

import (
	"context"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/flags"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/client"
	mobyclient "github.com/moby/moby/client"
)

const (
	KindDocker = "docker"
	KindPodman = "podman"

	// what an engine cannot do, as measured on Podman 4.3 to 6.2
	LacksBuildCache    = "build_cache"     // its API has no build cache to measure or empty
	LacksGPU           = "gpu"             // the API ignores device requests
	LacksMoveData      = "move_data"       // only Docker's folders are moved
	LacksRebootRestart = "restart_on_boot" // "unless-stopped" containers stay down after a reboot

	podmanSocket = "/run/podman/podman.sock"
	probeTimeout = 3 * time.Second
)

// Engine is one address that speaks the Docker API.
type Engine struct {
	// Host is empty for Docker: DOCKER_HOST, or the default socket, as ever.
	Host string
}

var (
	Docker = Engine{}
	Podman = Engine{Host: "unix://" + podmanSocket}
)

// Client is a client of the engine, at the API version the engine speaks.
func (e Engine) Client(opts ...client.Opt) (*client.Client, error) {
	// the environment is Docker's: its certificates do not go to another engine's socket
	address := client.FromEnv
	if e.Host != "" {
		address = client.WithHost(e.Host)
	}

	return client.NewClientWithOpts(append([]client.Opt{address, client.WithAPIVersionNegotiation()}, opts...)...)
}

// Moby is the same client from Docker's newer SDK, the one Compose uses.
func (e Engine) Moby() (*mobyclient.Client, error) {
	if e.Host != "" {
		return mobyclient.New(mobyclient.WithHost(e.Host))
	}

	return mobyclient.New(mobyclient.FromEnv)
}

// CLI is what Compose works through. What it prints goes to out, or to this
// process's own output when out is nil.
func (e Engine) CLI(out io.Writer) (*command.DockerCli, error) {
	var opts []command.CLIOption
	if out != nil {
		opts = append(opts, command.WithOutputStream(out), command.WithErrorStream(out))
	}
	cli, err := command.NewDockerCli(opts...)
	if err != nil {
		return nil, err
	}

	options := &flags.ClientOptions{}
	if e.Host != "" {
		options.Hosts = []string{e.Host}
	}
	if err := cli.Initialize(options); err != nil {
		return nil, err
	}

	return cli, nil
}

// Status is what an engine says of itself.
type Status struct {
	Kind       string
	Running    bool
	Version    string
	APIVersion string
	Default    bool // the one the apps run on
	Lacks      []string
}

// List is the engines of the box: the default one always, Podman when it answers.
func List(ctx context.Context) []Status {
	podman := Podman
	if _, err := os.Stat(podmanSocket); err != nil {
		return list(ctx, Docker, nil)
	}

	return list(ctx, Docker, &podman)
}

func list(ctx context.Context, main Engine, second *Engine) []Status {
	var first, other Status
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); first = main.status(ctx) }()
	if second != nil {
		other = second.status(ctx)
	}
	wg.Wait()

	first.Default = true
	// podman-docker links Docker's socket to Podman's: the same engine, listed once
	if !other.Running || other.Kind == first.Kind {
		return []Status{first}
	}

	return []Status{first, other}
}

func (e Engine) status(ctx context.Context) Status {
	down := Status{Kind: KindDocker}

	cli, err := e.Client()
	if err != nil {
		return down
	}
	defer cli.Close()

	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	version, err := cli.ServerVersion(ctx)
	if err != nil {
		return down
	}

	status := Status{Kind: kind(version), Running: true, Version: version.Version, APIVersion: version.APIVersion}
	status.Lacks = lacks(status.Kind, status.Version)

	return status
}

func kind(version types.Version) string {
	for _, component := range version.Components {
		if component.Name == "Podman Engine" {
			return KindPodman
		}
	}

	return KindDocker
}

func lacks(kind, version string) []string {
	if kind != KindPodman {
		return []string{}
	}

	missing := []string{LacksBuildCache, LacksGPU, LacksMoveData}
	if !atLeast(version, 6, 2) {
		missing = append(missing, LacksRebootRestart)
	}

	return missing
}

// atLeast is false for a version it cannot read.
func atLeast(version string, major, minor int) bool {
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return false
	}
	gotMajor, errMajor := strconv.Atoi(parts[0])
	gotMinor, errMinor := strconv.Atoi(parts[1])
	if errMajor != nil || errMinor != nil {
		return false
	}

	return gotMajor > major || gotMajor == major && gotMinor >= minor
}
