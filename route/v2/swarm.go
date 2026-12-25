package v2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/labstack/echo/v4"
	dockercontainer "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/swarm"
	mobyclient "github.com/moby/moby/client"
)

// The labels the core (CasaOS pkg/fleet, lot S1) sets on each node of the cluster.
const (
	nodeBoxID   = "recasaos.box.id"
	nodeBoxName = "recasaos.box.name"
	// serviceBoxes keeps the boxes a form asked for: several boxes are written as `!=` of
	// every other node, which cannot be read back as the list it was.
	serviceBoxes = "recasaos.swarm.boxes"
	// nodeAllow+<service> = true is on the nodes a service of several boxes may run on
	nodeAllow      = "recasaos.service."
	stackNamespace = "com.docker.stack.namespace"
)

// Why a box answers no service of a cluster.
const (
	swarmDockerMissing = "docker_missing"
	swarmPodman        = "podman"
	swarmNoCluster     = "no_cluster"
	swarmNotManager    = "not_manager"
)

// swarmClient is a seam: tests put a fake engine behind it.
var swarmClient = func() (*mobyclient.Client, error) { return engine.Docker.Moby() }

func swarmAnswer(ctx echo.Context, status int, message string, data map[string]any) error {
	body := map[string]any{"message": message}
	if data != nil {
		body["data"] = data
	}

	return ctx.JSON(status, body)
}

func swarmRefuse(ctx echo.Context, status int, reason, message string) error {
	return swarmAnswer(ctx, status, message, map[string]any{"reason": reason})
}

// swarmGate is the client of a Docker engine that manages a cluster, for the owner. When it is
// nil, the answer is written and err is what the handler returns.
func swarmGate(ctx echo.Context) (*mobyclient.Client, error) {
	if !isOwner(ctx) {
		return nil, forbidden(ctx)
	}
	cli, err := swarmClient()
	if err != nil {
		return nil, swarmRefuse(ctx, http.StatusServiceUnavailable, swarmDockerMissing, "Docker does not answer on this box")
	}
	c := ctx.Request().Context()
	info, err := cli.Info(c, mobyclient.InfoOptions{})
	if err != nil {
		cli.Close()
		return nil, swarmRefuse(ctx, http.StatusServiceUnavailable, swarmDockerMissing, "Docker does not answer on this box")
	}
	if info.Info.Swarm.LocalNodeState == swarm.LocalNodeStateActive && info.Info.Swarm.ControlAvailable {
		return cli, nil
	}
	defer cli.Close()
	if version, err := cli.ServerVersion(c, mobyclient.ServerVersionOptions{}); err == nil {
		for _, component := range version.Components {
			if component.Name == "Podman Engine" {
				return nil, swarmRefuse(ctx, http.StatusConflict, swarmPodman, "Podman cannot run a Swarm cluster")
			}
		}
	}
	if info.Info.Swarm.LocalNodeState == swarm.LocalNodeStateActive {
		return nil, swarmRefuse(ctx, http.StatusConflict, swarmNotManager, "this box is a worker of the cluster: manage its services from the master")
	}

	return nil, swarmRefuse(ctx, http.StatusConflict, swarmNoCluster, "this box is in no Swarm cluster")
}

// swarmError answers what Docker refused.
func swarmError(ctx echo.Context, err error) error {
	message := err.Error()
	switch {
	case cerrdefs.IsNotFound(err):
		return swarmAnswer(ctx, http.StatusNotFound, message, nil)
	case cerrdefs.IsConflict(err), cerrdefs.IsAlreadyExists(err):
		return swarmAnswer(ctx, http.StatusConflict, message, map[string]any{"reason": "conflict"})
	case cerrdefs.IsInvalidArgument(err):
		return swarmAnswer(ctx, http.StatusBadRequest, message, nil)
	// "update out of sequence": somebody else changed the service in between
	case strings.Contains(message, "out of sequence"):
		return swarmAnswer(ctx, http.StatusConflict, message, map[string]any{"reason": "changed"})
	}

	return swarmAnswer(ctx, http.StatusInternalServerError, message, nil)
}

func badSwarmRequest(ctx echo.Context, format string, args ...any) error {
	return swarmAnswer(ctx, http.StatusBadRequest, fmt.Sprintf(format, args...), nil)
}

type swarmPort struct {
	Published uint32 `json:"published"`
	Target    uint32 `json:"target"`
	Protocol  string `json:"protocol"`
	Mode      string `json:"mode"`
}

type swarmTask struct {
	ID           string `json:"id"`
	Slot         int    `json:"slot"`
	NodeID       string `json:"node_id"`
	BoxID        string `json:"box_id"`
	BoxName      string `json:"box_name"`
	State        string `json:"state"`
	DesiredState string `json:"desired_state"`
	Message      string `json:"message"`
	Error        string `json:"error"`
	Image        string `json:"image"`
	UpdatedAt    string `json:"updated_at"`
}

type swarmService struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Stack         string            `json:"stack"`
	Image         string            `json:"image"`
	Mode          string            `json:"mode"`
	Replicas      uint64            `json:"replicas"`
	Running       uint64            `json:"running"`
	Ports         []swarmPort       `json:"ports"`
	Boxes         []string          `json:"boxes"`
	Constraints   []string          `json:"constraints"`
	Env           map[string]string `json:"env"`
	UpdateState   string            `json:"update_state"`
	UpdateMessage string            `json:"update_message"`
	CanRollback   bool              `json:"can_rollback"`
	UpdatedAt     string            `json:"updated_at"`
	UpdateOrder   string            `json:"update_order"`
	Health        *swarmHealth      `json:"health"`
	MemoryLimit   int64             `json:"memory_limit"`
	CPULimit      float64           `json:"cpu_limit"`
	Tasks         []swarmTask       `json:"tasks"`
}

// swarmHealth is a health check in seconds; Test is a shell command (CMD-SHELL).
type swarmHealth struct {
	Test        string `json:"test"`
	Interval    uint32 `json:"interval"`
	Timeout     uint32 `json:"timeout"`
	StartPeriod uint32 `json:"start_period"`
	Retries     uint32 `json:"retries"`
}

// healthOf reads a spec's check back. A stack may write CMD or NONE: the words after it are the test.
func healthOf(h *dockercontainer.HealthConfig) *swarmHealth {
	if h == nil || len(h.Test) == 0 {
		return nil
	}
	test := ""
	switch h.Test[0] {
	case "NONE":
		test = "NONE"
	case "CMD-SHELL":
		test = strings.Join(h.Test[1:], " ")
	default: // CMD: each argument quoted, so the text sent back runs the same words
		quoted := []string{}
		for _, arg := range h.Test[1:] {
			quoted = append(quoted, shellQuote(arg))
		}
		test = strings.Join(quoted, " ")
	}

	return &swarmHealth{
		Test: test, Interval: uint32(h.Interval / time.Second), Timeout: uint32(h.Timeout / time.Second),
		StartPeriod: uint32(h.StartPeriod / time.Second), Retries: uint32(h.Retries),
	}
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellQuote(arg string) string {
	if shellSafe.MatchString(arg) {
		return arg
	}

	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// healthConfig is the check a form asks for; nil (test empty) is the image's own, NONE none at all.
func healthConfig(h *swarmHealth) (*dockercontainer.HealthConfig, error) {
	if h == nil || strings.TrimSpace(h.Test) == "" {
		if h != nil && (h.Interval != 0 || h.Timeout != 0 || h.StartPeriod != 0 || h.Retries != 0) {
			return nil, fmt.Errorf("a health check needs its test")
		}
		return nil, nil
	}
	if h.Interval > 86400 || h.Timeout > 86400 || h.StartPeriod > 86400 || h.Retries > 100 {
		return nil, fmt.Errorf("health: up to 86400 seconds and 100 retries")
	}
	if strings.TrimSpace(h.Test) == "NONE" {
		return &dockercontainer.HealthConfig{Test: []string{"NONE"}}, nil
	}
	second := func(n uint32) time.Duration { return time.Duration(n) * time.Second }

	return &dockercontainer.HealthConfig{
		Test: []string{"CMD-SHELL", h.Test}, Interval: second(h.Interval), Timeout: second(h.Timeout),
		StartPeriod: second(h.StartPeriod), Retries: int(h.Retries),
	}, nil
}

const minMemoryLimit = 6 << 20 // what Docker takes at least

// setLimits puts the memory and CPU limits on a task, keeping its other resources; 0 takes one off.
func setLimits(task *swarm.TaskSpec, memory *int64, cpu *float64) error {
	if memory == nil && cpu == nil {
		return nil
	}
	resources := swarm.ResourceRequirements{}
	if task.Resources != nil {
		resources = *task.Resources
	}
	limits := swarm.Limit{}
	if resources.Limits != nil {
		limits = *resources.Limits
	}
	if memory != nil {
		if *memory != 0 && *memory < minMemoryLimit {
			return fmt.Errorf("memory_limit: 0 (none) or at least 6 MiB")
		}
		if *memory < 0 {
			return fmt.Errorf("memory_limit: 0 (none) or at least 6 MiB")
		}
		limits.MemoryBytes = *memory
	}
	if cpu != nil {
		if *cpu < 0 || (*cpu != 0 && *cpu < 0.01) || *cpu > 1024 {
			return fmt.Errorf("cpu_limit: 0 (none) or 0.01 to 1024 cores")
		}
		limits.NanoCPUs = int64(math.Round(*cpu * 1e9))
	}
	resources.Limits = &limits
	if limits == (swarm.Limit{}) {
		resources.Limits = nil
	}
	task.Resources = &resources
	if resources.Limits == nil && resources.Reservations == nil && resources.SwapBytes == nil && resources.MemorySwappiness == nil {
		task.Resources = nil
	}

	return nil
}

func hostPort(ports []swarm.PortConfig) bool {
	for _, p := range ports {
		if p.PublishMode == swarm.PortConfigPublishModeHost {
			return true
		}
	}

	return false
}

// rollouts are how a form's service updates and rolls back: the new task first, so the service
// never stops, and back to the old spec by itself when the new one fails. A port in host mode
// cannot be held by two tasks of one box: such a service stops the old task first.
func rollouts(ports []swarm.PortConfig) (*swarm.UpdateConfig, *swarm.UpdateConfig) {
	order := swarm.UpdateOrderStartFirst
	if hostPort(ports) {
		order = swarm.UpdateOrderStopFirst
	}

	return &swarm.UpdateConfig{Parallelism: 1, Order: order, FailureAction: swarm.UpdateFailureActionRollback},
		&swarm.UpdateConfig{Parallelism: 1, Order: order}
}

func orderOf(spec swarm.ServiceSpec) swarm.UpdateOrder {
	if spec.UpdateConfig == nil || spec.UpdateConfig.Order == "" {
		return swarm.UpdateOrderStopFirst // Docker's default
	}

	return spec.UpdateConfig.Order
}

// setOrder sets the order of both the update and the rollback of a spec, keeping the rest.
func setOrder(spec *swarm.ServiceSpec, order swarm.UpdateOrder) {
	for _, config := range []**swarm.UpdateConfig{&spec.UpdateConfig, &spec.RollbackConfig} {
		changed := swarm.UpdateConfig{Parallelism: 1}
		if *config != nil {
			changed = **config
		}
		changed.Order = order
		*config = &changed
	}
}

// GetSwarmServices lists the services of the cluster with their tasks.
func (a *AppManagement) GetSwarmServices(ctx echo.Context) error {
	cli, err := swarmGate(ctx)
	if cli == nil {
		return err
	}
	defer cli.Close()
	c := ctx.Request().Context()

	services, err := cli.ServiceList(c, mobyclient.ServiceListOptions{Status: true})
	if err != nil {
		return swarmError(ctx, err)
	}
	tasks, err := cli.TaskList(c, mobyclient.TaskListOptions{})
	if err != nil {
		return swarmError(ctx, err)
	}
	nodes, err := cli.NodeList(c, mobyclient.NodeListOptions{})
	if err != nil {
		return swarmError(ctx, err)
	}
	byNode := map[string]swarm.Node{}
	for _, node := range nodes.Items {
		byNode[node.ID] = node
	}
	byService := map[string][]swarmTask{}
	for _, task := range tasks.Items {
		node := byNode[task.NodeID]
		image := ""
		if task.Spec.ContainerSpec != nil {
			image = task.Spec.ContainerSpec.Image
		}
		byService[task.ServiceID] = append(byService[task.ServiceID], swarmTask{
			ID: task.ID, Slot: task.Slot, NodeID: task.NodeID,
			BoxID: node.Spec.Labels[nodeBoxID], BoxName: node.Spec.Labels[nodeBoxName],
			State: string(task.Status.State), DesiredState: string(task.DesiredState),
			Message: task.Status.Message, Error: task.Status.Err, Image: image,
			UpdatedAt: task.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
		})
	}

	list := []swarmService{}
	for _, s := range services.Items {
		out := swarmService{
			ID: s.ID, Name: s.Spec.Name, Stack: s.Spec.Labels[stackNamespace],
			Mode: "replicated", Ports: []swarmPort{}, Boxes: boxesOf(s.Spec), Constraints: []string{}, Env: map[string]string{},
			CanRollback: s.PreviousSpec != nil, UpdatedAt: s.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
			UpdateOrder: string(orderOf(s.Spec)), Tasks: byService[s.ID],
		}
		if r := s.Spec.TaskTemplate.Resources; r != nil && r.Limits != nil {
			out.MemoryLimit, out.CPULimit = r.Limits.MemoryBytes, float64(r.Limits.NanoCPUs)/1e9
		}
		if out.Tasks == nil {
			out.Tasks = []swarmTask{}
		}
		if spec := s.Spec.TaskTemplate.ContainerSpec; spec != nil {
			out.Image, out.Health = spec.Image, healthOf(spec.Healthcheck)
			for _, entry := range spec.Env {
				k, v, _ := strings.Cut(entry, "=")
				out.Env[k] = v
			}
		}
		if p := s.Spec.TaskTemplate.Placement; p != nil && p.Constraints != nil {
			out.Constraints = p.Constraints
		}
		switch {
		case s.Spec.Mode.Global != nil:
			out.Mode = "global"
		case s.Spec.Mode.Replicated != nil && s.Spec.Mode.Replicated.Replicas != nil:
			out.Replicas = *s.Spec.Mode.Replicated.Replicas
		case s.Spec.Mode.Replicated == nil:
			out.Mode = "job" // a replicated or global job, which no form of this API makes
		}
		if s.ServiceStatus != nil {
			out.Running = s.ServiceStatus.RunningTasks
			if out.Mode == "global" {
				out.Replicas = s.ServiceStatus.DesiredTasks
			}
		}
		// the ports as published, the ones Docker chose included
		ports := s.Endpoint.Ports
		if len(ports) == 0 && s.Spec.EndpointSpec != nil {
			ports = s.Spec.EndpointSpec.Ports
		}
		for _, p := range ports {
			out.Ports = append(out.Ports, swarmPort{Published: p.PublishedPort, Target: p.TargetPort, Protocol: string(p.Protocol), Mode: string(p.PublishMode)})
		}
		if s.UpdateStatus != nil {
			out.UpdateState, out.UpdateMessage = string(s.UpdateStatus.State), s.UpdateStatus.Message
		}
		list = append(list, out)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })

	return ctx.JSON(http.StatusOK, map[string]any{"data": map[string]any{"services": list}})
}

// boxesOf reads the boxes a service may run on: what a form recorded, else its `==` on a box id.
func boxesOf(spec swarm.ServiceSpec) []string {
	if recorded := spec.Labels[serviceBoxes]; recorded != "" {
		return strings.Split(recorded, ",")
	}
	boxes := []string{}
	if spec.TaskTemplate.Placement == nil {
		return boxes
	}
	for _, c := range spec.TaskTemplate.Placement.Constraints {
		c = strings.ReplaceAll(c, " ", "")
		if id, ok := strings.CutPrefix(c, "node.labels."+nodeBoxID+"=="); ok {
			boxes = append(boxes, id)
		} else if id, ok := strings.CutPrefix(c, "node.id=="); ok {
			boxes = append(boxes, id)
		}
	}

	return boxes
}

// a service name as Docker takes it
var swarmNameRule = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

var envKeyRule = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)

type swarmForm struct {
	Name     string            `json:"name"`
	Image    string            `json:"image"`
	Mode     string            `json:"mode"`
	Replicas *uint64           `json:"replicas"`
	Ports    []swarmPort       `json:"ports"`
	Boxes    []string          `json:"boxes"`
	Env      map[string]string `json:"env"`
	Health   *swarmHealth      `json:"health"`
	Memory   int64             `json:"memory_limit"`
	CPU      float64           `json:"cpu_limit"`
}

func portConfigs(ports []swarmPort) ([]swarm.PortConfig, error) {
	out := []swarm.PortConfig{}
	seen := map[string]bool{}
	for _, p := range ports {
		if p.Target < 1 || p.Target > 65535 || p.Published > 65535 {
			return nil, fmt.Errorf("a port is 1 to 65535 (published 0: Docker chooses one)")
		}
		protocol := cmpOr(p.Protocol, "tcp")
		if protocol != "tcp" && protocol != "udp" {
			return nil, fmt.Errorf("protocol is tcp or udp, not %q", p.Protocol)
		}
		mode := cmpOr(p.Mode, string(swarm.PortConfigPublishModeIngress))
		if mode != string(swarm.PortConfigPublishModeIngress) && mode != string(swarm.PortConfigPublishModeHost) {
			return nil, fmt.Errorf("mode is ingress or host, not %q", p.Mode)
		}
		if key := fmt.Sprint(p.Published, "/", protocol); p.Published != 0 {
			if seen[key] {
				return nil, fmt.Errorf("port %s is published twice", key)
			}
			seen[key] = true
		}
		out = append(out, swarm.PortConfig{TargetPort: p.Target, PublishedPort: p.Published, Protocol: network.IPProtocol(protocol), PublishMode: swarm.PortConfigPublishMode(mode)})
	}

	return out, nil
}

func cmpOr(value, fallback string) string {
	if value == "" {
		return fallback
	}

	return value
}

func envList(env map[string]string) ([]string, error) {
	out := []string{}
	for k, v := range env {
		if !envKeyRule.MatchString(k) {
			return nil, fmt.Errorf("%q is no variable name", k)
		}
		out = append(out, k+"="+v)
	}
	sort.Strings(out)

	return out, nil
}

// placement writes the boxes a service may run on. An entry is a box id, or the node id of a
// node that has none (a master that is no box of its own fleet). Constraints are all true at
// once and say only == or !=: one entry is `==` on it; several are a label of the service's
// own, set on the nodes chosen and taken off the others, so that a box that joins later is not
// one of them. The core keeps every `recasaos.` label of a node when the owner edits its own.
func placement(ctx context.Context, cli *mobyclient.Client, service string, boxes []string) (*swarm.Placement, error) {
	if len(boxes) == 0 {
		return nil, nil
	}
	nodes, err := cli.NodeList(ctx, mobyclient.NodeListOptions{})
	if err != nil {
		return nil, err
	}
	// what each entry names: a box label, or a node without one
	byEntry := map[string]string{}
	for _, node := range nodes.Items {
		if id := node.Spec.Labels[nodeBoxID]; id != "" {
			byEntry[id] = "node.labels." + nodeBoxID + "==" + id
		} else {
			byEntry[node.ID] = "node.id==" + node.ID
		}
	}
	for _, box := range boxes {
		if byEntry[box] == "" {
			return nil, errUnknownBox{box}
		}
	}
	if len(boxes) == 1 {
		return &swarm.Placement{Constraints: []string{byEntry[boxes[0]]}}, nil
	}
	key := nodeAllow + service
	for _, node := range nodes.Items {
		chosen := slices.Contains(boxes, node.Spec.Labels[nodeBoxID]) || slices.Contains(boxes, node.ID)
		if err := setNodeLabel(ctx, cli, node, key, chosen); err != nil {
			return nil, err
		}
	}

	return &swarm.Placement{Constraints: []string{"node.labels." + key + "==true"}}, nil
}

// setNodeLabel puts key=true on a node, or takes it off, when it is not so already.
func setNodeLabel(ctx context.Context, cli *mobyclient.Client, node swarm.Node, key string, on bool) error {
	if (node.Spec.Labels[key] == "true") == on {
		return nil
	}
	spec := node.Spec
	spec.Labels = cloneLabels(spec.Labels)
	if on {
		spec.Labels[key] = "true"
	} else {
		delete(spec.Labels, key)
	}
	_, err := cli.NodeUpdate(ctx, node.ID, mobyclient.NodeUpdateOptions{Version: node.Version, Spec: spec})

	return err
}

// unlabelNodes takes a removed service's own label off every node, and says which it could not.
func unlabelNodes(ctx context.Context, cli *mobyclient.Client, service string) []string {
	left := []string{}
	nodes, err := cli.NodeList(ctx, mobyclient.NodeListOptions{})
	if err != nil {
		return append(left, "nodes: "+err.Error())
	}
	for _, node := range nodes.Items {
		if err := setNodeLabel(ctx, cli, node, nodeAllow+service, false); err != nil {
			left = append(left, "node "+node.ID+": "+err.Error())
		}
	}

	return left
}

type errUnknownBox struct{ box string }

func (e errUnknownBox) Error() string { return fmt.Sprintf("box %q is no node of the cluster", e.box) }

// CreateSwarmService creates a service from the form.
func (a *AppManagement) CreateSwarmService(ctx echo.Context) error {
	cli, err := swarmGate(ctx)
	if cli == nil {
		return err
	}
	defer cli.Close()
	var form swarmForm
	if err := ctx.Bind(&form); err != nil {
		return badSwarmRequest(ctx, "the body is not a service form")
	}
	if !swarmNameRule.MatchString(form.Name) {
		return badSwarmRequest(ctx, "name: letters, digits, '_', '.', '-', up to 63, starting with a letter or digit")
	}
	if strings.TrimSpace(form.Image) == "" || strings.ContainsAny(form.Image, " \t\n") {
		return badSwarmRequest(ctx, "image is required")
	}
	mode := swarm.ServiceMode{}
	switch form.Mode {
	case "", "replicated":
		replicas := uint64(1)
		if form.Replicas != nil {
			replicas = *form.Replicas
		}
		mode.Replicated = &swarm.ReplicatedService{Replicas: &replicas}
	case "global":
		if form.Replicas != nil {
			return badSwarmRequest(ctx, "a global service runs one task on each box: it takes no replicas")
		}
		mode.Global = &swarm.GlobalService{}
	default:
		return badSwarmRequest(ctx, "mode is replicated or global, not %q", form.Mode)
	}
	ports, err := portConfigs(form.Ports)
	if err != nil {
		return badSwarmRequest(ctx, "%s", err)
	}
	env, err := envList(form.Env)
	if err != nil {
		return badSwarmRequest(ctx, "%s", err)
	}
	health, err := healthConfig(form.Health)
	if err != nil {
		return badSwarmRequest(ctx, "%s", err)
	}
	task := swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: form.Image, Env: env, Healthcheck: health}}
	if err := setLimits(&task, &form.Memory, &form.CPU); err != nil {
		return badSwarmRequest(ctx, "%s", err)
	}
	c := ctx.Request().Context()
	// before any node label is touched: a service of that name may own the label already
	if _, err := cli.ServiceInspect(c, form.Name, mobyclient.ServiceInspectOptions{}); err == nil {
		return swarmAnswer(ctx, http.StatusConflict, "a service of the cluster has that name", map[string]any{"reason": "conflict"})
	} else if !cerrdefs.IsNotFound(err) {
		return swarmError(ctx, err)
	}
	// several boxes label their nodes first: a failure after that takes the labels off again
	undo := func() {
		if len(form.Boxes) > 1 {
			unlabelNodes(c, cli, form.Name)
		}
	}
	place, err := placement(c, cli, form.Name, form.Boxes)
	if errors.As(err, new(errUnknownBox)) {
		return badSwarmRequest(ctx, "%s", err)
	} else if err != nil {
		undo()
		return swarmError(ctx, err)
	}
	task.Placement = place
	spec := swarm.ServiceSpec{
		Annotations:  swarm.Annotations{Name: form.Name, Labels: map[string]string{}},
		Mode:         mode,
		TaskTemplate: task,
		EndpointSpec: &swarm.EndpointSpec{Ports: ports},
	}
	spec.UpdateConfig, spec.RollbackConfig = rollouts(ports)
	if len(form.Boxes) > 1 {
		spec.Labels[serviceBoxes] = strings.Join(form.Boxes, ",")
	}
	// the registry is asked for the digest: each node then pulls the image of its own architecture
	created, err := cli.ServiceCreate(c, mobyclient.ServiceCreateOptions{Spec: spec, QueryRegistry: true})
	if err != nil {
		undo()
		return swarmError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, map[string]any{"data": map[string]any{"id": created.ID, "warnings": nonNil(created.Warnings)}})
}

func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}

	return list
}

type swarmUpdate struct {
	Image    *string            `json:"image"`
	Env      *map[string]string `json:"env"`
	Ports    *[]swarmPort       `json:"ports"`
	Replicas *uint64            `json:"replicas"`
	Order    *string            `json:"update_order"`
	Health   *swarmHealth       `json:"health"`
	Memory   *int64             `json:"memory_limit"`
	CPU      *float64           `json:"cpu_limit"`
}

// UpdateSwarmService changes a service: Swarm rolls its tasks over to the new spec.
func (a *AppManagement) UpdateSwarmService(ctx echo.Context, id string) error {
	cli, err := swarmGate(ctx)
	if cli == nil {
		return err
	}
	defer cli.Close()
	var change swarmUpdate
	if err := ctx.Bind(&change); err != nil {
		return badSwarmRequest(ctx, "the body is not a service change")
	}
	if change == (swarmUpdate{}) {
		return badSwarmRequest(ctx, "nothing to change: image, env, ports, replicas, update_order, health, memory_limit or cpu_limit")
	}
	if change.Order != nil && *change.Order != string(swarm.UpdateOrderStartFirst) && *change.Order != string(swarm.UpdateOrderStopFirst) {
		return badSwarmRequest(ctx, "update_order is start-first or stop-first, not %q", *change.Order)
	}
	c := ctx.Request().Context()
	inspected, err := cli.ServiceInspect(c, id, mobyclient.ServiceInspectOptions{})
	if err != nil {
		return swarmError(ctx, err)
	}
	s := inspected.Service
	spec := s.Spec
	if spec.TaskTemplate.ContainerSpec == nil {
		return swarmAnswer(ctx, http.StatusConflict, "this service runs no container", map[string]any{"reason": "not_a_container"})
	}
	cs := *spec.TaskTemplate.ContainerSpec
	spec.TaskTemplate.ContainerSpec = &cs
	queryRegistry := false
	if change.Image != nil {
		if strings.TrimSpace(*change.Image) == "" || strings.ContainsAny(*change.Image, " \t\n") {
			return badSwarmRequest(ctx, "image is required")
		}
		cs.Image, queryRegistry = *change.Image, true
		// a stack keeps the image it was given here: a later deploy compares with it
		if _, ok := spec.Labels["com.docker.stack.image"]; ok {
			spec.Labels = cloneLabels(spec.Labels)
			spec.Labels["com.docker.stack.image"] = *change.Image
		}
	}
	if change.Env != nil {
		if cs.Env, err = envList(*change.Env); err != nil {
			return badSwarmRequest(ctx, "%s", err)
		}
	}
	if change.Ports != nil {
		ports, err := portConfigs(*change.Ports)
		if err != nil {
			return badSwarmRequest(ctx, "%s", err)
		}
		endpoint := swarm.EndpointSpec{}
		if spec.EndpointSpec != nil {
			endpoint = *spec.EndpointSpec
		}
		endpoint.Ports = ports
		spec.EndpointSpec = &endpoint
	}
	if change.Replicas != nil {
		if spec.Mode.Replicated == nil {
			return swarmAnswer(ctx, http.StatusConflict, "only a replicated service is scaled", map[string]any{"reason": "not_replicated"})
		}
		replicas := *change.Replicas
		spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: &replicas}
	}
	if change.Health != nil {
		if cs.Healthcheck, err = healthConfig(change.Health); err != nil {
			return badSwarmRequest(ctx, "%s", err)
		}
	}
	if err := setLimits(&spec.TaskTemplate, change.Memory, change.CPU); err != nil {
		return badSwarmRequest(ctx, "%s", err)
	}
	warnings := []string{}
	host := spec.EndpointSpec != nil && hostPort(spec.EndpointSpec.Ports)
	switch {
	case change.Order != nil && host && swarm.UpdateOrder(*change.Order) == swarm.UpdateOrderStartFirst:
		return swarmAnswer(ctx, http.StatusConflict, "a port in host mode cannot be held by two tasks of one box: this service updates stop-first", map[string]any{"reason": "host_port"})
	case change.Order != nil:
		setOrder(&spec, swarm.UpdateOrder(*change.Order))
	// a port put in host mode on a start-first service: the old task has to stop first now
	case change.Ports != nil && host && (orderOf(spec) == swarm.UpdateOrderStartFirst || spec.RollbackConfig != nil && spec.RollbackConfig.Order == swarm.UpdateOrderStartFirst):
		setOrder(&spec, swarm.UpdateOrderStopFirst)
		warnings = append(warnings, "a port is in host mode: the service now updates and rolls back stop-first")
	}
	updated, err := cli.ServiceUpdate(c, s.ID, mobyclient.ServiceUpdateOptions{Version: s.Version, Spec: spec, QueryRegistry: queryRegistry})
	if err != nil {
		return swarmError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, map[string]any{"data": map[string]any{"id": s.ID, "warnings": append(warnings, nonNil(updated.Warnings)...)}})
}

func cloneLabels(labels map[string]string) map[string]string {
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		out[k] = v
	}

	return out
}

// RollbackSwarmService puts a service back to the spec it had before its last update.
func (a *AppManagement) RollbackSwarmService(ctx echo.Context, id string) error {
	cli, err := swarmGate(ctx)
	if cli == nil {
		return err
	}
	defer cli.Close()
	c := ctx.Request().Context()
	inspected, err := cli.ServiceInspect(c, id, mobyclient.ServiceInspectOptions{})
	if err != nil {
		return swarmError(ctx, err)
	}
	s := inspected.Service
	if s.PreviousSpec == nil {
		return swarmAnswer(ctx, http.StatusConflict, "this service has no earlier spec to go back to", map[string]any{"reason": "no_previous_spec"})
	}
	// the engine goes back to its own PreviousSpec, as `docker service rollback` asks it
	updated, err := cli.ServiceUpdate(c, s.ID, mobyclient.ServiceUpdateOptions{Version: s.Version, Spec: s.Spec, Rollback: "previous"})
	if err != nil {
		return swarmError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, map[string]any{"data": map[string]any{"id": s.ID, "warnings": nonNil(updated.Warnings)}})
}

// RemoveSwarmService removes a service and so its tasks on every box.
func (a *AppManagement) RemoveSwarmService(ctx echo.Context, id string) error {
	cli, err := swarmGate(ctx)
	if cli == nil {
		return err
	}
	defer cli.Close()
	c := ctx.Request().Context()
	inspected, err := cli.ServiceInspect(c, id, mobyclient.ServiceInspectOptions{})
	if err != nil {
		return swarmError(ctx, err)
	}
	s := inspected.Service
	if _, err := cli.ServiceRemove(c, s.ID, mobyclient.ServiceRemoveOptions{}); err != nil {
		return swarmError(ctx, err)
	}
	left := []string{}
	if s.Spec.Labels[serviceBoxes] != "" {
		left = unlabelNodes(c, cli, s.Spec.Name)
	}

	return ctx.JSON(http.StatusOK, map[string]any{"data": map[string]any{"id": s.ID, "left": left}})
}
