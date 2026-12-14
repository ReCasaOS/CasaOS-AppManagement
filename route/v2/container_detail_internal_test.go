package v2

import (
	"testing"

	"github.com/docker/go-connections/nat"
)

func TestContainerPortsListsADualStackBindingOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		bindings []nat.PortBinding
		want     int
	}{
		{"one binding", []nat.PortBinding{{HostIP: "0.0.0.0", HostPort: "8080"}}, 1},
		{"IPv4 and IPv6 bindings", []nat.PortBinding{{HostIP: "0.0.0.0", HostPort: "8080"}, {HostIP: "::", HostPort: "8080"}}, 1},
		{"two host ports", []nat.PortBinding{{HostIP: "0.0.0.0", HostPort: "8080"}, {HostIP: "0.0.0.0", HostPort: "9090"}}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := containerPorts(nat.PortMap{"80/tcp": tc.bindings})
			if len(got) != tc.want {
				t.Fatalf("got %d rows, want %d", len(got), tc.want)
			}
		})
	}
}
