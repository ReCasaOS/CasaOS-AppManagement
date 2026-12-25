package v2

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/cli/cli/compose/convert"
	interp "github.com/docker/cli/cli/compose/interpolation"
	"github.com/docker/cli/cli/compose/loader"
	composetypes "github.com/docker/cli/cli/compose/types"
	"github.com/docker/go-connections/nat"
	"github.com/labstack/echo/v4"
	"github.com/moby/moby/api/types/swarm"
	mobyclient "github.com/moby/moby/client"
)

// A stack is what `docker stack deploy` makes of a file: services, networks, secrets and
// configs named `<stack>_<name>`, each labelled com.docker.stack.namespace=<stack>. The file
// is read by Docker's own stack loader and converter, so it means what it means to
// `docker stack deploy`; only the calls to the engine are written here.

var stackNameRule = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// stackMTU is the MTU option of an overlay network: the core sets it on `ingress` in a fleet
// (the private network is at 1280, and a larger overlay loses big packets without a word).
const stackMTU = "com.docker.network.driver.mtu"

type stackRefusal struct {
	Key     string `json:"key"`
	Service string `json:"service,omitempty"`
	Why     string `json:"why"`
}

// refusedKeys are the keys of a service that Swarm drops while they change what runs.
var refusedKeys = map[string]string{
	"container_name": "Swarm names the containers of a service itself",
	"env_file":       "it would read a file of this box",
	"tmpfs":          "Swarm drops it: use a volume of type tmpfs",
}

// ignoredKeys change nothing of what runs: they are dropped and named in the answer.
var ignoredKeys = map[string]string{
	"depends_on": "Swarm starts every service at once and restarts the ones that fail",
	"expose":     "services on one network reach each other on any port",
}

func init() {
	for _, key := range composetypes.UnsupportedProperties {
		if key == "build" {
			refusedKeys[key] = "Swarm builds no image: push it to a registry and name it"
			continue
		}
		refusedKeys[key] = "Swarm would drop it, and the service would not run as written"
	}
}

// scanStack lists what is refused in the file as parsed, before Docker's loader reads it:
// the loader itself reads env_file from the disk.
func scanStack(dict map[string]any) (refused []stackRefusal, ignored []stackRefusal) {
	services, _ := dict["services"].(map[string]any)
	for name, raw := range services {
		service, _ := raw.(map[string]any)
		for key, value := range service {
			// Swarm restarts a task that stops in any case: only a restart that is not wanted changes what runs
			if key == "restart" && (value == "always" || value == "unless-stopped") {
				ignored = append(ignored, stackRefusal{Key: key, Service: name, Why: "Swarm restarts a stopped task by itself: deploy.restart_policy sets how"})
				continue
			}
			if why, ok := refusedKeys[key]; ok {
				refused = append(refused, stackRefusal{Key: key, Service: name, Why: why})
			}
			if why, ok := ignoredKeys[key]; ok {
				ignored = append(ignored, stackRefusal{Key: key, Service: name, Why: why})
			}
		}
		if key := restrictedPort(service["ports"]); key != "" {
			refused = append(refused, stackRefusal{Key: "ports", Service: name, Why: key + ": Swarm publishes a port on every address of every box"})
		}
		labels := []any{service["labels"]}
		if deploy, ok := service["deploy"].(map[string]any); ok {
			labels = append(labels, deploy["labels"])
		}
		for _, l := range labels {
			if key := composeLabel(l); key != "" {
				refused = append(refused, stackRefusal{Key: "labels", Service: name, Why: key + ": a label of the box's own apps"})
			}
		}
	}
	for _, section := range []string{"secrets", "configs"} {
		objects, _ := dict[section].(map[string]any)
		for name, raw := range objects {
			if object, ok := raw.(map[string]any); ok && object["file"] != nil {
				refused = append(refused, stackRefusal{Key: section + "." + name + ".file", Why: "it would read a file of this box: create it with `external: true`"})
			}
		}
	}

	return refused, ignored
}

// restrictedPort is the first port of a service bound to one address (127.0.0.1:8080:80, or a
// long form's host_ip), which the stack loader drops without a word, or "".
func restrictedPort(ports any) string {
	list, _ := ports.([]any)
	for _, port := range list {
		ip := ""
		switch p := port.(type) {
		case string:
			mappings, err := nat.ParsePortSpec(p)
			if err == nil && len(mappings) > 0 {
				ip = mappings[0].Binding.HostIP
			}
		case map[string]any:
			ip = fmt.Sprint(p["host_ip"])
			if p["host_ip"] == nil {
				ip = ""
			}
		}
		if ip != "" && ip != "0.0.0.0" && ip != "::" && ip != "[::]" {
			return fmt.Sprint(port)
		}
	}

	return ""
}

// composeLabel is a com.docker.compose.* key among labels in either form, or "": the box's
// app screens would take the container for one of its apps.
func composeLabel(labels any) string {
	var keys []string
	switch l := labels.(type) {
	case map[string]any:
		for k := range l {
			keys = append(keys, k)
		}
	case []any:
		for _, item := range l {
			keys = append(keys, strings.SplitN(fmt.Sprint(item), "=", 2)[0])
		}
	}
	for _, k := range keys {
		if strings.HasPrefix(k, "com.docker.compose.") {
			return k
		}
	}

	return ""
}

// scanLoaded lists what the loaded file binds of the boxes' own disks.
func scanLoaded(config *composetypes.Config) (refused []stackRefusal) {
	for _, service := range config.Services {
		for name, network := range service.Networks {
			if network != nil && (network.Ipv4Address != "" || network.Ipv6Address != "") {
				refused = append(refused, stackRefusal{Key: "networks." + name + ".ipv4_address", Service: service.Name, Why: "Swarm drops a fixed address: a task gets one of the network"})
			}
		}
		for _, volume := range service.Volumes {
			if volume.Type == "bind" {
				refused = append(refused, stackRefusal{Key: "volumes", Service: service.Name, Why: volume.Source + ": a folder of a box; use a named volume"})
			}
		}
	}
	for name, volume := range config.Volumes {
		bind := volume.DriverOpts["type"] == "none"
		for _, option := range strings.Split(volume.DriverOpts["o"], ",") {
			bind = bind || option == "bind" || option == "rbind"
		}
		if bind {
			refused = append(refused, stackRefusal{Key: "volumes." + name + ".driver_opts", Why: "it binds a folder of a box"})
		}
	}

	return refused
}

type stackDeploy struct {
	Name string `json:"name"`
	File string `json:"file"`
}

// DeploySwarmStack deploys a pasted stack file, or updates the stack of that name.
func (a *AppManagement) DeploySwarmStack(ctx echo.Context) error {
	cli, err := swarmGate(ctx)
	if cli == nil {
		return err
	}
	defer cli.Close()
	var body stackDeploy
	if err := ctx.Bind(&body); err != nil {
		return badSwarmRequest(ctx, "the body is a stack name and file")
	}
	if !stackNameRule.MatchString(body.Name) {
		return badSwarmRequest(ctx, "name: lower-case letters, digits, '_', '-', up to 63, starting with a letter or digit")
	}
	if strings.TrimSpace(body.File) == "" {
		return badSwarmRequest(ctx, "file is required")
	}
	dict, err := loader.ParseYAML([]byte(body.File))
	if err != nil {
		return badSwarmRequest(ctx, "the file is no YAML: %s", err)
	}
	refused, ignored := scanStack(dict)
	if len(refused) > 0 {
		return stackRefused(ctx, refused)
	}
	// no environment: a ${VAR} of the file is not this service's own; each one read is named in the answer (empty, or its default)
	unset := map[string]bool{}
	config, err := loader.Load(composetypes.ConfigDetails{
		WorkingDir:  "/nonexistent",
		ConfigFiles: []composetypes.ConfigFile{{Filename: "stack.yml", Config: dict}},
		Environment: map[string]string{},
	}, func(o *loader.Options) {
		o.Interpolate.LookupValue = interp.LookupValue(func(name string) (string, bool) { unset[name] = true; return "", false })
	})
	if err != nil {
		return badSwarmRequest(ctx, "%s", err)
	}
	if refused := scanLoaded(config); len(refused) > 0 {
		return stackRefused(ctx, refused)
	}
	if len(config.Services) == 0 {
		return badSwarmRequest(ctx, "the file has no service")
	}

	c := ctx.Request().Context()
	names, err := deployStack(c, cli, convert.NewNamespace(body.Name), config)
	// what the file names and the cluster lacks (an external network, secret or config)
	if errdefs.IsNotFound(err) {
		return badSwarmRequest(ctx, "%s", err)
	} else if err != nil {
		return swarmError(ctx, err)
	}
	if ignored == nil {
		ignored = []stackRefusal{}
	}
	sortRefusals(ignored)
	variables := []string{}
	for name := range unset {
		variables = append(variables, name)
	}
	sort.Strings(variables)

	return ctx.JSON(http.StatusOK, map[string]any{"data": map[string]any{"name": body.Name, "services": names, "ignored": ignored, "variables": variables}})
}

func sortRefusals(list []stackRefusal) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].Service != list[j].Service {
			return list[i].Service < list[j].Service
		}
		return list[i].Key < list[j].Key
	})
}

func stackRefused(ctx echo.Context, refused []stackRefusal) error {
	sortRefusals(refused)

	return swarmAnswer(ctx, http.StatusBadRequest, "the stack file asks for what a cluster service cannot do here", map[string]any{"reason": "refused_keys", "refused": refused})
}

// deployStack is the engine's part of `docker stack deploy` (cli/command/stack), without
// prune and without waiting: networks, secrets and configs, then each service.
func deployStack(ctx context.Context, cli *mobyclient.Client, namespace convert.Namespace, config *composetypes.Config) ([]string, error) {
	declared := map[string]struct{}{}
	for _, service := range config.Services {
		if len(service.Networks) == 0 {
			declared["default"] = struct{}{}
		}
		for network := range service.Networks {
			declared[network] = struct{}{}
		}
	}
	networks, externals := convert.Networks(namespace, config.Networks, declared)
	// what the file needs of the cluster is checked before anything is made
	for _, name := range externals {
		if _, err := cli.NetworkInspect(ctx, name, mobyclient.NetworkInspectOptions{}); err != nil {
			return nil, fmt.Errorf("external network %s: %w", name, err)
		}
	}
	filter := mobyclient.Filters{}.Add("label", convert.LabelNamespace+"="+namespace.Name())
	existing, err := cli.NetworkList(ctx, mobyclient.NetworkListOptions{Filters: filter})
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, n := range existing.Items {
		have[n.Name] = true
	}
	mtu := ""
	if ingress, err := cli.NetworkInspect(ctx, "ingress", mobyclient.NetworkInspectOptions{}); err == nil {
		mtu = ingress.Network.Options[stackMTU]
	}
	for name, create := range networks {
		if have[name] {
			continue
		}
		if create.Driver == "" {
			create.Driver = "overlay"
		}
		if create.Driver == "overlay" && mtu != "" && create.Options[stackMTU] == "" {
			options := map[string]string{stackMTU: mtu}
			for k, v := range create.Options {
				options[k] = v
			}
			create.Options = options
		}
		if _, err := cli.NetworkCreate(ctx, name, create); err != nil {
			return nil, fmt.Errorf("network %s: %w", name, err)
		}
	}

	secrets, err := convert.Secrets(namespace, config.Secrets)
	if err != nil {
		return nil, err
	}
	for _, spec := range secrets {
		inspected, err := cli.SecretInspect(ctx, spec.Name, mobyclient.SecretInspectOptions{})
		switch {
		case err == nil:
			_, err = cli.SecretUpdate(ctx, inspected.Secret.ID, mobyclient.SecretUpdateOptions{Version: inspected.Secret.Version, Spec: spec})
		case errdefs.IsNotFound(err):
			_, err = cli.SecretCreate(ctx, mobyclient.SecretCreateOptions{Spec: spec})
		}
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", spec.Name, err)
		}
	}
	configs, err := convert.Configs(namespace, config.Configs)
	if err != nil {
		return nil, err
	}
	for _, spec := range configs {
		inspected, err := cli.ConfigInspect(ctx, spec.Name, mobyclient.ConfigInspectOptions{})
		switch {
		case err == nil:
			_, err = cli.ConfigUpdate(ctx, inspected.Config.ID, mobyclient.ConfigUpdateOptions{Version: inspected.Config.Version, Spec: spec})
		case errdefs.IsNotFound(err):
			_, err = cli.ConfigCreate(ctx, mobyclient.ConfigCreateOptions{Spec: spec})
		}
		if err != nil {
			return nil, fmt.Errorf("config %s: %w", spec.Name, err)
		}
	}

	services, err := convert.Services(ctx, namespace, config, cli)
	if err != nil {
		return nil, err
	}
	running, err := cli.ServiceList(ctx, mobyclient.ServiceListOptions{Filters: filter})
	if err != nil {
		return nil, err
	}
	byName := map[string]swarm.Service{}
	for _, s := range running.Items {
		byName[s.Spec.Name] = s
	}
	names := []string{}
	for internal, spec := range services {
		name := namespace.Scope(internal)
		names = append(names, name)
		if s, ok := byName[name]; ok {
			// the image as written did not change: keep the digest the registry gave last time,
			// or every deploy would roll the tasks over
			image := spec.TaskTemplate.ContainerSpec.Image
			query := image != s.Spec.Labels[convert.LabelImage]
			if !query {
				spec.TaskTemplate.ContainerSpec.Image = s.Spec.TaskTemplate.ContainerSpec.Image
			}
			spec.TaskTemplate.ForceUpdate = s.Spec.TaskTemplate.ForceUpdate
			if _, err := cli.ServiceUpdate(ctx, s.ID, mobyclient.ServiceUpdateOptions{Version: s.Version, Spec: spec, QueryRegistry: query}); err != nil {
				return nil, fmt.Errorf("service %s: %w", name, err)
			}
			continue
		}
		if _, err := cli.ServiceCreate(ctx, mobyclient.ServiceCreateOptions{Spec: spec, QueryRegistry: true}); err != nil {
			return nil, fmt.Errorf("service %s: %w", name, err)
		}
	}
	sort.Strings(names)

	return names, nil
}

// networkWait is how long a stack's networks are retried while its tasks stop.
var networkWait = 10 * time.Second

// RemoveSwarmStack removes everything labelled with the stack's name.
func (a *AppManagement) RemoveSwarmStack(ctx echo.Context, name string) error {
	cli, err := swarmGate(ctx)
	if cli == nil {
		return err
	}
	defer cli.Close()
	if !stackNameRule.MatchString(name) {
		return badSwarmRequest(ctx, "no stack has that name")
	}
	c := ctx.Request().Context()
	filter := mobyclient.Filters{}.Add("label", convert.LabelNamespace+"="+name)
	services, err := cli.ServiceList(c, mobyclient.ServiceListOptions{Filters: filter})
	if err != nil {
		return swarmError(ctx, err)
	}
	networks, err := cli.NetworkList(c, mobyclient.NetworkListOptions{Filters: filter})
	if err != nil {
		return swarmError(ctx, err)
	}
	secrets, err := cli.SecretList(c, mobyclient.SecretListOptions{Filters: filter})
	if err != nil {
		return swarmError(ctx, err)
	}
	configs, err := cli.ConfigList(c, mobyclient.ConfigListOptions{Filters: filter})
	if err != nil {
		return swarmError(ctx, err)
	}
	if len(services.Items)+len(networks.Items)+len(secrets.Items)+len(configs.Items) == 0 {
		return swarmAnswer(ctx, http.StatusNotFound, "no stack has that name", nil)
	}

	left := []string{}
	for _, s := range services.Items {
		if _, err := cli.ServiceRemove(c, s.ID, mobyclient.ServiceRemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
			left = append(left, "service "+s.Spec.Name+": "+err.Error())
		}
	}
	for _, s := range secrets.Items {
		if _, err := cli.SecretRemove(c, s.ID, mobyclient.SecretRemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
			left = append(left, "secret "+s.Spec.Name+": "+err.Error())
		}
	}
	for _, s := range configs.Items {
		if _, err := cli.ConfigRemove(c, s.ID, mobyclient.ConfigRemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
			left = append(left, "config "+s.Spec.Name+": "+err.Error())
		}
	}
	// a network stays in use until the tasks on it have stopped
	deadline := time.Now().Add(networkWait)
	for _, n := range networks.Items {
		for {
			_, err := cli.NetworkRemove(c, n.ID, mobyclient.NetworkRemoveOptions{})
			if err == nil || errdefs.IsNotFound(err) {
				break
			}
			if time.Now().After(deadline) || c.Err() != nil {
				left = append(left, "network "+n.Name+": "+err.Error())
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}

	return ctx.JSON(http.StatusOK, map[string]any{"data": map[string]any{"name": name, "left": left}})
}
