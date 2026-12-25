package service

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
)

// A task of a Swarm service runs as a container of the box it was placed on: the app grid
// lists the cluster's services elsewhere and must not take it for an app of the box.
func TestTheAppListLeavesSwarmTasksOut(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.41")
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[
				{"Id":"plain","Names":["/plain"],"Image":"nginx","State":"running","Labels":{}},
				{"Id":"task","Names":["/web.1.x"],"Image":"nginx","State":"running","Labels":{"com.docker.swarm.service.id":"s1","com.docker.swarm.task.id":"t1"}}
			]`))
		}
	}))
	defer server.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())
	// the list adds Podman's containers when its socket is there: not this fixture's
	if engine.PodmanHere() {
		t.Skip("a Podman socket on this machine would add its own containers")
	}

	_, local := (&dockerService{}).GetContainerAppList(nil, nil, nil)
	if len(*local) != 1 || (*local)[0].ID != "plain" {
		t.Fatalf("listed %+v, want the plain container alone", *local)
	}
}
