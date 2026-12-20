package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/docker/docker/api/types"
)

// fake answers as an engine whose /version names component.
func fake(t *testing.T, component, version, api string) Engine {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", api)
		if strings.HasSuffix(r.URL.Path, "/version") {
			fmt.Fprintf(w, `{"Version":%q,"ApiVersion":%q,"Components":[{"Name":%q,"Version":%q}]}`, version, api, component, version)
			return
		}
		fmt.Fprint(w, "OK")
	}))
	t.Cleanup(server.Close)

	return Engine{Host: "tcp://" + server.Listener.Addr().String()}
}

func TestBothEnginesAreListedAndDockerIsTheDefault(t *testing.T) {
	podman := fake(t, "Podman Engine", "5.4.2", "1.41")

	got := list(context.Background(), fake(t, "Engine", "29.10.2", "1.51"), &podman)

	if len(got) != 2 {
		t.Fatalf("engines = %+v, want two", got)
	}
	if d := got[0]; d.Kind != KindDocker || !d.Default || !d.Running || d.Version != "29.10.2" || d.APIVersion != "1.51" || len(d.Lacks) != 0 {
		t.Errorf("docker = %+v", d)
	}
	if p := got[1]; p.Kind != KindPodman || p.Default || !p.Running || p.Version != "5.4.2" || !slices.Contains(p.Lacks, LacksRebootRestart) {
		t.Errorf("podman = %+v", p)
	}
}

func TestAStoppedDockerIsStillListed(t *testing.T) {
	got := list(context.Background(), Engine{Host: "tcp://127.0.0.1:1"}, nil)

	if len(got) != 1 || got[0].Kind != KindDocker || got[0].Running || !got[0].Default {
		t.Fatalf("engines = %+v, want docker, not running", got)
	}
}

func TestAPodmanThatDoesNotAnswerIsNotListed(t *testing.T) {
	got := list(context.Background(), fake(t, "Engine", "29.10.2", "1.51"), &Engine{Host: "tcp://127.0.0.1:1"})

	if len(got) != 1 {
		t.Fatalf("engines = %+v, want docker only", got)
	}
}

func TestPodmanBehindDockersSocketIsListedOnce(t *testing.T) {
	podman := fake(t, "Podman Engine", "5.4.2", "1.41")

	got := list(context.Background(), podman, &podman)

	if len(got) != 1 || got[0].Kind != KindPodman || !got[0].Default {
		t.Fatalf("engines = %+v, want podman once, the default", got)
	}
}

func TestDockerFollowsTheEnvironmentAndPodmanDoesNot(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1234")

	for e, want := range map[Engine]string{Docker: "tcp://127.0.0.1:1234", Podman: "unix:///run/podman/podman.sock"} {
		cli, err := e.Client()
		if err != nil {
			t.Fatal(err)
		}
		if got := cli.DaemonHost(); got != want {
			t.Errorf("client host = %q, want %q", got, want)
		}

		moby, err := e.Moby()
		if err != nil {
			t.Fatal(err)
		}
		if got := moby.DaemonHost(); got != want {
			t.Errorf("moby client host = %q, want %q", got, want)
		}

		dockerCli, err := e.CLI(nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := dockerCli.Client().DaemonHost(); got != want {
			t.Errorf("compose host = %q, want %q", got, want)
		}
	}
}

func TestRestartOnBootFromPodman62(t *testing.T) {
	for version, missing := range map[string]bool{"4.3.1": true, "5.7.0": true, "6.1.9": true, "6.2.0": false, "6.10.0": false, "7.0.0": false, "6.2.0-dev": false, "": true, "dev": true} {
		if got := slices.Contains(lacks(KindPodman, version), LacksRebootRestart); got != missing {
			t.Errorf("podman %q lacks the restart on boot = %v, want %v", version, got, missing)
		}
	}
}

func TestAnEngineWithoutComponentsIsDocker(t *testing.T) {
	if got := kind(types.Version{Version: "20.10.0"}); got != KindDocker {
		t.Errorf("kind = %q", got)
	}
}

func TestDockersCertificatesStayOffPodman(t *testing.T) {
	t.Setenv("DOCKER_CERT_PATH", t.TempDir()) // no certificate there: Docker's client cannot be made

	if _, err := Docker.Client(); err == nil {
		t.Fatal("Docker's client ignored DOCKER_CERT_PATH")
	}
	if _, err := Podman.Client(); err != nil {
		t.Fatal(err)
	}
	if _, err := Podman.Moby(); err != nil {
		t.Fatal(err)
	}
}
