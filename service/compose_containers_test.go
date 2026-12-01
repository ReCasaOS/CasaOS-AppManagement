package service_test

import (
	"net/netip"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"gotest.tools/v3/assert"
)

// CasaOS#223: the grid reads every compose container in one list; what each app gets must be what Ps gave it.
func TestGroupComposeContainers(t *testing.T) {
	labels := func(project, service string) map[string]string {
		return map[string]string{api.ProjectLabel: project, api.ServiceLabel: service, api.ConfigHashLabel: "h"}
	}
	got := service.GroupComposeContainers([]container.Summary{
		{ID: "a", Names: []string{"/other/alias", "/jellyfin"}, State: container.StateRunning, Status: "Up 2 hours (healthy)", Labels: labels("jellyfin", "jellyfin"),
			Ports: []container.PortSummary{{PrivatePort: 8920, PublicPort: 8920, Type: "tcp"}, {IP: netip.MustParseAddr("0.0.0.0"), PrivatePort: 8096, PublicPort: 8096, Type: "tcp"}}},
		{ID: "b", Names: []string{"/immich-db"}, State: container.StateRunning, Status: "Up 3 seconds (health: starting)", Labels: labels("immich", "db")},
		{ID: "c", Names: []string{"/immich-server"}, State: container.StateRunning, Status: "Up 1 minute (unhealthy)", Labels: labels("immich", "server")},
		{ID: "d", Names: []string{"/immich-init"}, State: container.StateExited, Status: "Exited (137) 5 minutes ago", Labels: labels("immich", "init")},
		{ID: "e", Names: []string{"/immich-server-2"}, State: container.StateRunning, Status: "Up 1 minute", Labels: labels("immich", "server")},
	})

	assert.Equal(t, len(got), 2)
	jellyfin := got["jellyfin"]["jellyfin"][0]
	assert.Equal(t, jellyfin.Name, "jellyfin")
	assert.Equal(t, jellyfin.Health, container.Healthy)
	assert.Equal(t, jellyfin.Project, "jellyfin")
	// sorted by the container's port, as Ps does
	assert.DeepEqual(t, jellyfin.Publishers, api.PortPublishers{{URL: "0.0.0.0", TargetPort: 8096, PublishedPort: 8096, Protocol: "tcp"}, {TargetPort: 8920, PublishedPort: 8920, Protocol: "tcp"}})

	assert.Equal(t, got["immich"]["db"][0].Health, container.Starting)
	assert.Equal(t, len(got["immich"]["server"]), 2)
	assert.Equal(t, got["immich"]["server"][0].Health, container.Unhealthy)
	assert.Equal(t, got["immich"]["server"][1].Health, container.HealthStatus(""))
	init := got["immich"]["init"][0]
	assert.Equal(t, init.ExitCode, 137)
	assert.Equal(t, init.Health, container.HealthStatus(""))
	assert.Equal(t, init.Status, "Exited (137) 5 minutes ago")
}
