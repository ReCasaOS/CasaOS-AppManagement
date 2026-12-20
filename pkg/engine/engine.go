// Package engine names the container engines of the box and is the one place that
// creates their clients: Docker, and Podman through its Docker-compatible API, for the apps
// installed on it.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/cli/cli/flags"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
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

	dockerSocket = "/var/run/docker.sock"
	probeTimeout = 3 * time.Second

	// ListTimeout is how long Podman has to list what it runs. One that takes the question and never
	// answers must not hold Docker's apps.
	ListTimeout = 5 * time.Second
)

// podmanSocket is a variable so tests can put another one there.
var podmanSocket = "/run/podman/podman.sock"

// Engine is one address that speaks the Docker API.
type Engine struct {
	// Host is empty for Docker: DOCKER_HOST, or the default socket, as ever.
	Host string
}

var (
	Docker = Engine{}
	Podman = Engine{Host: "unix://" + podmanSocket}
)

// PodmanHere says Podman's socket is there, and is not Docker's own (podman-docker links one to
// the other: the same engine, which Docker names). A look at the disk, no question asked: most
// boxes have no Podman and must pay nothing for it.
func PodmanHere() bool {
	podman, err := os.Stat(podmanSocket)
	if err != nil {
		return false
	}
	if host := os.Getenv(client.EnvOverrideHost); host != "" {
		return host != Podman.Host
	}
	docker, err := os.Stat(dockerSocket)

	return err != nil || !os.SameFile(podman, docker)
}

// PodmanRemoved says Podman is not installed any more, rather than stopped: nothing can run on it.
func PodmanRemoved() bool {
	_, err := exec.LookPath("podman")

	return err != nil && !PodmanHere()
}

// All is the engines of the box, Docker first.
func All() []Engine {
	if PodmanHere() {
		return []Engine{Docker, Podman}
	}

	return []Engine{Docker}
}

// OfContainer is the engine that has the container: Docker unless only Podman knows it. For an id,
// which no two engines share; a name can be in both, and Docker's wins.
func OfContainer(ctx context.Context, id string) Engine {
	on, _ := FindContainer(ctx, id)

	return on
}

// FindContainer is OfContainer for what must not be done on the wrong engine: it fails when an
// engine could not be asked.
func FindContainer(ctx context.Context, id string) (Engine, error) {
	if !PodmanHere() {
		return Docker, nil
	}
	inDocker, errDocker := Docker.hasContainer(ctx, id)
	if inDocker {
		return Docker, nil
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	inPodman, errPodman := Podman.hasContainer(ctx, id)
	if inPodman {
		return Podman, nil
	}

	return Docker, errors.Join(errDocker, errPodman)
}

// Health is what the last health check of the container found, "" when there is none.
func (e Engine) Health(ctx context.Context, id string) string {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cli, err := e.Client()
	if err != nil {
		return ""
	}
	defer cli.Close()
	c, err := cli.ContainerInspect(ctx, id)
	if err != nil || c.State == nil || c.State.Health == nil {
		return ""
	}

	return string(c.State.Health.Status)
}

// ByHealth is the ids of the running containers and their health, which Podman leaves out of the
// status line Docker writes it in.
func (e Engine) ByHealth(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, ListTimeout)
	defer cancel()
	cli, err := e.Client()
	if err != nil {
		return nil, err
	}
	defer cli.Close()
	out := map[string]string{}
	for _, health := range []string{"healthy", "unhealthy", "starting"} {
		list, err := cli.ContainerList(ctx, container.ListOptions{Filters: filters.NewArgs(filters.Arg("health", health))})
		if err != nil {
			return nil, err
		}
		for _, c := range list {
			out[c.ID] = health
		}
	}

	return out, nil
}

// StoppedByPerson says whether somebody stopped the container, which only Podman's own API tells.
// One that is gone was removed: somebody's doing as well.
func (e Engine) StoppedByPerson(ctx context.Context, id string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cli, err := e.Client()
	if err != nil {
		return false, err
	}
	defer cli.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://podman/v4.0.0/libpod/containers/"+url.PathEscape(id)+"/json", nil)
	if err != nil {
		return false, err
	}
	response, err := cli.HTTPClient().Do(request)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusNotFound:
		return true, nil
	case http.StatusOK:
	default:
		return false, fmt.Errorf("Podman answered %s", response.Status)
	}
	var c struct{ State struct{ StoppedByUser bool } }
	err = json.NewDecoder(response.Body).Decode(&c)

	return c.State.StoppedByUser, err
}

func (e Engine) hasContainer(ctx context.Context, id string) (bool, error) {
	cli, err := e.Client()
	if err != nil {
		return false, err
	}
	defer cli.Close()
	_, err = cli.ContainerInspect(ctx, id)
	if client.IsErrNotFound(err) {
		return false, nil
	}

	return err == nil, err
}

// ErrMute is a Podman that takes the questions and does not answer them.
var ErrMute = errors.New("Podman does not answer")

// muteFor is how long a mute Podman is not asked again: each question costs its whole timeout, and
// the dashboard asks every few seconds. Its apps read as unknown for as long once it answers again.
const muteFor = 10 * time.Second

var mute struct {
	sync.Mutex
	until time.Time
}

// answers fails for a Podman that is mute, so that nobody waits for it: most of what is asked of an
// engine has no deadline of its own. One that is stopped says so by itself, and at once.
func (e Engine) answers() error {
	if e == Docker {
		return nil
	}
	mute.Lock()
	defer mute.Unlock()
	if time.Now().Before(mute.until) {
		return ErrMute
	}
	cli, err := e.client()
	if err != nil {
		return err
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	if _, _ = cli.Ping(ctx); ctx.Err() != nil {
		mute.until = time.Now().Add(muteFor)
		return ErrMute
	}

	return nil
}

// Client is a client of the engine, at the API version the engine speaks.
func (e Engine) Client(opts ...client.Opt) (*client.Client, error) {
	if err := e.answers(); err != nil {
		return nil, err
	}

	return e.client(opts...)
}

func (e Engine) client(opts ...client.Opt) (*client.Client, error) {
	// the environment is Docker's: its certificates do not go to another engine's socket
	address := client.FromEnv
	if e.Host != "" {
		address = client.WithHost(e.Host)
	}

	return client.NewClientWithOpts(append([]client.Opt{address, client.WithAPIVersionNegotiation()}, opts...)...)
}

// Moby is the same client from Docker's newer SDK, the one Compose uses.
func (e Engine) Moby() (*mobyclient.Client, error) {
	if err := e.answers(); err != nil {
		return nil, err
	}
	if e.Host != "" {
		return mobyclient.New(mobyclient.WithHost(e.Host))
	}

	return mobyclient.New(mobyclient.FromEnv)
}

// CLI is what Compose works through. What it prints goes to out, or to this
// process's own output when out is nil.
func (e Engine) CLI(out io.Writer) (*command.DockerCli, error) {
	if err := e.answers(); err != nil {
		return nil, err
	}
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
	if !PodmanHere() {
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
