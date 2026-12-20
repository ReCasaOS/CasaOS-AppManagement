package service

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"go.uber.org/zap"
)

// ListAllComposeContainers is every compose container of the box, grouped by project, then by
// service: what ComposeApp.Containers answers for one app, read in a single ContainerList. Compose's
// Ps lists the containers of one project and inspects each of them, so the dashboard's grid cost
// Docker a list and an inspect per container for every app, every five seconds (CasaOS#223). A route
// test replaces it, as there is no daemon to ask there.
var ListAllComposeContainers = func(ctx context.Context) (map[string]map[string][]api.ContainerSummary, error) {
	groups, err := composeContainersOf(ctx, engine.Docker)
	if err != nil || !engine.PodmanHere() {
		return groups, err
	}
	listing, cancel := context.WithTimeout(ctx, engine.ListTimeout)
	defer cancel()
	podman, err := composeContainersOf(listing, engine.Podman)
	if err != nil {
		// its apps read as having no container, which is what can be said of them
		for _, app := range PodmanApps.List() {
			delete(groups, app)
		}
		logger.Error("Podman's containers cannot be listed", zap.Error(err))
		return groups, nil
	}
	health, err := engine.Podman.ByHealth(ctx)
	if err != nil {
		logger.Error("the health of Podman's containers cannot be read", zap.Error(err))
	}
	for project, services := range podman {
		// a name both engines have is one app, on its own engine
		if groups[project] != nil && EngineOf(project) != engine.Podman {
			continue
		}
		for _, containers := range services {
			for i := range containers {
				containers[i].Health = container.HealthStatus(health[containers[i].ID])
			}
		}
		groups[project] = services
	}

	return groups, nil
}

func composeContainersOf(ctx context.Context, e engine.Engine) (map[string]map[string][]api.ContainerSummary, error) {
	_, dockerClient, err := apiService(e)
	if err != nil {
		return nil, err
	}
	defer dockerClient.Close()

	// Ps's own filters, all projects at once: a project label and a config hash, one-off containers included as Ps{All} does
	listed, err := dockerClient.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", api.ProjectLabel).Add("label", api.ConfigHashLabel),
	})
	if err != nil {
		return nil, err
	}

	return GroupComposeContainers(listed.Items), nil
}

// GroupComposeContainers turns a container list into what Ps would have answered for each project.
// Health and exit code are read from the list's Status line, where Docker writes them, instead of an
// inspect. Mounts and networks are left out: no reader of the grid looks at them.
func GroupComposeContainers(items []container.Summary) map[string]map[string][]api.ContainerSummary {
	result := map[string]map[string][]api.ContainerSummary{}
	for _, ctr := range items {
		project, service := ctr.Labels[api.ProjectLabel], ctr.Labels[api.ServiceLabel]
		if result[project] == nil {
			result[project] = map[string][]api.ContainerSummary{}
		}
		result[project][service] = append(result[project][service], composeContainerSummary(ctr))
	}
	return result
}

func composeContainerSummary(ctr container.Summary) api.ContainerSummary {
	health, exitCode := healthAndExitCodeOf(ctr.State, ctr.Status)
	return api.ContainerSummary{
		ID:         ctr.ID,
		Name:       canonicalContainerName(ctr.Names),
		Names:      ctr.Names,
		Image:      ctr.Image,
		Project:    ctr.Labels[api.ProjectLabel],
		Service:    ctr.Labels[api.ServiceLabel],
		Command:    ctr.Command,
		State:      ctr.State,
		Status:     ctr.Status,
		Created:    ctr.Created,
		Labels:     ctr.Labels,
		SizeRw:     ctr.SizeRw,
		SizeRootFs: ctr.SizeRootFs,
		Health:     health,
		ExitCode:   exitCode,
		Publishers: containerPublishers(ctr.Ports),
	}
}

// healthAndExitCodeOf reads what an inspect gives Ps from Docker's Status line: "Up 2 hours (healthy)",
// "Up 3 seconds (health: starting)", "Exited (137) 5 minutes ago". As in Ps, health only for a running
// container, an exit code only for an exited or dead one.
func healthAndExitCodeOf(state container.ContainerState, status string) (container.HealthStatus, int) {
	switch state {
	case container.StateRunning:
		switch {
		case strings.Contains(status, "(unhealthy)"):
			return container.Unhealthy, 0
		case strings.Contains(status, "(healthy)"):
			return container.Healthy, 0
		case strings.Contains(status, "(health: starting)"):
			return container.Starting, 0
		}
	case container.StateExited, container.StateDead:
		var code int
		if _, err := fmt.Sscanf(status, "Exited (%d)", &code); err == nil {
			return "", code
		}
	}
	return "", 0
}

// canonicalContainerName is Ps's: the name without a link path ("/app", not "/other/alias"), without its slash
func canonicalContainerName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	for _, name := range names {
		if strings.LastIndex(name, "/") == 0 {
			return name[1:]
		}
	}
	return strings.TrimPrefix(names[0], "/")
}

func containerPublishers(ports []container.PortSummary) []api.PortPublisher {
	ports = append([]container.PortSummary(nil), ports...)
	sort.Slice(ports, func(i, j int) bool { return ports[i].PrivatePort < ports[j].PrivatePort })
	publishers := make([]api.PortPublisher, len(ports))
	for i, p := range ports {
		var url string
		if p.IP.IsValid() {
			url = p.IP.String()
		}
		publishers[i] = api.PortPublisher{URL: url, TargetPort: int(p.PrivatePort), PublishedPort: int(p.PublicPort), Protocol: p.Type}
	}
	return publishers
}
