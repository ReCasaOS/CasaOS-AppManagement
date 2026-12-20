package engine

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
)

// onSocket is an engine with one container, behind a unix socket.
func onSocket(t *testing.T, id string) string {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "engine.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("API-Version", "1.41")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			fmt.Fprintf(w, `[{"Id":%q}]`, id)
		case strings.Contains(r.URL.Path, "/libpod/containers/"+id+"/"):
			fmt.Fprint(w, `{"State":{"StoppedByUser":true}}`)
		case strings.Contains(r.URL.Path, "/containers/"+id+"/"):
			fmt.Fprintf(w, `{"Id":%q}`, id)
		case strings.Contains(r.URL.Path, "/containers/"):
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"No such container"}`)
		}
	}))
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	return socket
}

func TestAContainerIsAskedOfTheEngineThatHasIt(t *testing.T) {
	ctx := context.Background()
	wasSocket, wasPodman := podmanSocket, Podman
	t.Cleanup(func() { podmanSocket, Podman = wasSocket, wasPodman })
	t.Setenv(client.EnvOverrideHost, "unix://"+onSocket(t, "in-docker"))
	podmanSocket = onSocket(t, "in-podman")
	Podman = Engine{Host: "unix://" + podmanSocket}

	if OfContainer(ctx, "in-docker") != Docker || OfContainer(ctx, "in-podman") != Podman || OfContainer(ctx, "nowhere") != Docker {
		t.Error("a container is given to the wrong engine")
	}
	if yes, err := Podman.StoppedByPerson(ctx, "in-podman"); err != nil || !yes {
		t.Errorf("stopped by a person = %v, %v", yes, err)
	}
	if yes, err := Podman.StoppedByPerson(ctx, "removed"); err != nil || !yes {
		t.Errorf("a removed container: stopped by a person = %v, %v", yes, err)
	}

	every, err := NewEvery()
	if err != nil {
		t.Fatal(err)
	}
	defer every.Close()
	// before any list: found by asking both
	if c, err := every.ContainerInspect(ctx, "in-podman"); err != nil || c.ID != "in-podman" {
		t.Errorf("inspect = %+v, %v", c.ContainerJSONBase, err)
	}
	if _, err := every.ContainerInspect(ctx, "nowhere"); !client.IsErrNotFound(err) {
		t.Errorf("a container of no engine: %v", err)
	}
	list, err := every.ContainerList(ctx, container.ListOptions{})
	if err != nil || len(list) != 2 || every.OnPodman("in-docker") || !every.OnPodman("in-podman") {
		t.Errorf("list = %+v, %v", list, err)
	}

	// Podman gone: Docker's alone, and no error
	podmanSocket = filepath.Join(t.TempDir(), "none.sock")
	if list, err := every.ContainerList(ctx, container.ListOptions{}); err != nil || len(list) != 1 {
		t.Errorf("list without Podman = %+v, %v", list, err)
	}
}

func TestPodmanBehindDockersHostIsNoSecondEngine(t *testing.T) {
	was := podmanSocket
	t.Cleanup(func() { podmanSocket = was })
	podmanSocket = onSocket(t, "one")
	if !PodmanHere() {
		t.Fatal("Podman's socket is there")
	}
	t.Setenv(client.EnvOverrideHost, Podman.Host)
	if PodmanHere() {
		t.Error("the engine behind Docker's host counts twice")
	}
}
