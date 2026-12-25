package v2

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/labstack/echo/v4"
	"github.com/moby/moby/api/types/swarm"
	mobyclient "github.com/moby/moby/client"
	"gotest.tools/v3/assert"
	is "gotest.tools/v3/assert/cmp"
)

// fakeSwarm is a Docker engine that manages a cluster, at the HTTP level: the paths, queries
// and bodies the routes send are the ones a real engine would get.
type fakeSwarm struct {
	mu        sync.Mutex
	state     string // LocalNodeState
	manager   bool
	podman    bool
	services  []swarm.Service
	tasks     []swarm.Task
	nodes     []swarm.Node
	networks  []map[string]any
	ingress   map[string]string // the options of the ingress network
	updateErr int               // the status an update answers, 0 = ok
	createErr int               // the status a service creation answers, 0 = ok
	logs      []byte            // what /services/{id}/logs answers, frames as the engine writes them
	logHang   bool              // the logs answer their frames, then wait as a node that does not answer
	busy      int               // how many times a network removal answers "in use"
	calls     []string
	bodies    map[string][]byte
}

var apiPrefix = regexp.MustCompile(`^/v[0-9.]+`)

func (f *fakeSwarm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := apiPrefix.ReplaceAllString(r.URL.Path, "")
	body, _ := io.ReadAll(r.Body)
	call := r.Method + " " + path
	if r.URL.RawQuery != "" {
		call += "?" + r.URL.RawQuery
	}
	f.calls = append(f.calls, call)
	f.bodies[r.Method+" "+path] = body
	answer := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	refuse := func(status int, message string) { answer(status, map[string]string{"message": message}) }
	service := func(id string) (int, bool) {
		for i, s := range f.services {
			if s.ID == id || s.Spec.Name == id {
				return i, true
			}
		}
		return 0, false
	}

	switch {
	case path == "/_ping":
		w.Header().Set("Api-Version", "1.47")
		_, _ = w.Write([]byte("OK"))
	case path == "/info":
		answer(http.StatusOK, map[string]any{"Swarm": map[string]any{"LocalNodeState": f.state, "ControlAvailable": f.manager}})
	case path == "/version":
		components := []map[string]string{{"Name": "Engine"}}
		if f.podman {
			components = []map[string]string{{"Name": "Podman Engine"}}
		}
		answer(http.StatusOK, map[string]any{"Version": "29.1.0", "ApiVersion": "1.47", "Components": components})
	case path == "/services" && r.Method == http.MethodGet:
		out := []swarm.Service{}
		for _, s := range f.services {
			if labelled(r, s.Spec.Labels) {
				out = append(out, s)
			}
		}
		answer(http.StatusOK, out)
	case path == "/tasks":
		answer(http.StatusOK, f.tasks)
	case path == "/nodes":
		answer(http.StatusOK, f.nodes)
	case strings.HasPrefix(path, "/nodes/") && strings.HasSuffix(path, "/update"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/nodes/"), "/update")
		for i := range f.nodes {
			if f.nodes[i].ID == id {
				f.nodes[i].Spec = swarm.NodeSpec{} // a node's spec is replaced whole, as the engine does
				_ = json.Unmarshal(body, &f.nodes[i].Spec)
			}
		}
		w.WriteHeader(http.StatusOK)
	case path == "/services/create":
		if f.createErr != 0 {
			refuse(f.createErr, "rpc error: code = InvalidArgument desc = port 8080 is already in use")
			return
		}
		answer(http.StatusCreated, map[string]any{"ID": "new-service"})
	case strings.HasPrefix(path, "/distribution/"):
		refuse(http.StatusNotFound, "no such image in this test")
	case strings.HasPrefix(path, "/services/") && strings.HasSuffix(path, "/logs"):
		w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(f.logs)
		w.(http.Flusher).Flush()
		if f.logHang {
			<-r.Context().Done()
		}
	case strings.HasPrefix(path, "/services/") && strings.HasSuffix(path, "/update"):
		if f.updateErr != 0 {
			refuse(f.updateErr, "rpc error: code = Unknown desc = update out of sequence")
			return
		}
		answer(http.StatusOK, map[string]any{"Warnings": []string{}})
	case strings.HasPrefix(path, "/services/"):
		i, ok := service(strings.TrimPrefix(path, "/services/"))
		if !ok {
			refuse(http.StatusNotFound, "service not found")
			return
		}
		if r.Method == http.MethodDelete {
			f.services = append(f.services[:i], f.services[i+1:]...)
			w.WriteHeader(http.StatusOK)
			return
		}
		answer(http.StatusOK, f.services[i])
	case path == "/networks/ingress":
		answer(http.StatusOK, map[string]any{"Name": "ingress", "Options": f.ingress})
	case path == "/networks" && r.Method == http.MethodGet:
		out := []map[string]any{}
		for _, n := range f.networks {
			labels, _ := n["Labels"].(map[string]string)
			if labelled(r, labels) {
				out = append(out, n)
			}
		}
		answer(http.StatusOK, out)
	case path == "/networks/create":
		answer(http.StatusCreated, map[string]any{"Id": "new-network"})
	case strings.HasPrefix(path, "/networks/") && r.Method == http.MethodDelete:
		if f.busy > 0 {
			f.busy--
			refuse(http.StatusForbidden, "network is in use")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case path == "/secrets" || path == "/configs":
		answer(http.StatusOK, []any{})
	case strings.HasPrefix(path, "/secrets/") || strings.HasPrefix(path, "/configs/"):
		if strings.HasSuffix(path, "/create") {
			answer(http.StatusCreated, map[string]any{"ID": "new"})
			return
		}
		refuse(http.StatusNotFound, "not found")
	default:
		refuse(http.StatusNotFound, "the fake engine has no "+call)
	}
}

// labelled applies the request's label filters, as the engine does.
func labelled(r *http.Request, labels map[string]string) bool {
	var filters map[string]map[string]bool
	_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
	for want := range filters["label"] {
		key, value, _ := strings.Cut(want, "=")
		if got, ok := labels[key]; !ok || got != value {
			return false
		}
	}
	return true
}

func (f *fakeSwarm) called(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeSwarm) body(t *testing.T, key string, v any) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.NilError(t, json.Unmarshal(f.bodies[key], v), "no body for %s", key)
}

func replicas(n uint64) *uint64 { return &n }

// newFakeSwarm is a manager of a cluster of two boxes and a node that is no box.
func newFakeSwarm(t *testing.T) *fakeSwarm {
	t.Helper()
	f := &fakeSwarm{state: "active", manager: true, bodies: map[string][]byte{}, ingress: map[string]string{stackMTU: "1280"}}
	node := func(id, box, name string) swarm.Node {
		n := swarm.Node{ID: id}
		n.Spec.Labels = map[string]string{}
		if box != "" {
			n.Spec.Labels = map[string]string{nodeBoxID: box, nodeBoxName: name}
		}
		return n
	}
	f.nodes = []swarm.Node{node("n1", "box-a", "Attic"), node("n2", "box-b", "Basement"), node("n3", "", "")}
	web := swarm.Service{ID: "s1", Meta: swarm.Meta{Version: swarm.Version{Index: 7}}}
	web.Spec.Name = "web"
	web.Spec.Labels = map[string]string{stackNamespace: "site"}
	web.Spec.Mode.Replicated = &swarm.ReplicatedService{Replicas: replicas(2)}
	web.Spec.TaskTemplate.ContainerSpec = &swarm.ContainerSpec{Image: "nginx:1@sha256:abc", Env: []string{"A=1"}}
	web.Spec.TaskTemplate.Placement = &swarm.Placement{Constraints: []string{"node.labels.recasaos.box.id == box-a"}}
	web.Endpoint.Ports = []swarm.PortConfig{{PublishedPort: 8080, TargetPort: 80, Protocol: "tcp", PublishMode: "ingress"}}
	web.ServiceStatus = &swarm.ServiceStatus{RunningTasks: 1, DesiredTasks: 2}
	web.UpdateStatus = &swarm.UpdateStatus{State: "rollback_completed", Message: "rolled back"}
	web.PreviousSpec = &swarm.ServiceSpec{}
	agent := swarm.Service{ID: "s2"}
	agent.Spec.Name = "agent"
	agent.Spec.Mode.Global = &swarm.GlobalService{}
	agent.Spec.TaskTemplate.ContainerSpec = &swarm.ContainerSpec{Image: "exporter:2"}
	agent.ServiceStatus = &swarm.ServiceStatus{RunningTasks: 3, DesiredTasks: 3}
	f.services = []swarm.Service{web, agent}
	task := swarm.Task{ID: "t1", ServiceID: "s1", NodeID: "n1", Slot: 1, DesiredState: "running"}
	task.UpdatedAt = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	task.Status = swarm.TaskStatus{State: "failed", Message: "started", Err: "exit 1"}
	task.Spec.ContainerSpec = &swarm.ContainerSpec{Image: "nginx:1@sha256:abc"}
	f.tasks = []swarm.Task{task}

	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	old := swarmClient
	t.Cleanup(func() { swarmClient = old })
	swarmClient = func() (*mobyclient.Client, error) {
		return mobyclient.New(mobyclient.WithHost("tcp://" + strings.TrimPrefix(server.URL, "http://")))
	}
	return f
}

type swarmCall func(a *AppManagement, ctx echo.Context) error

var swarmRoutes = map[string]swarmCall{
	"list":     func(a *AppManagement, c echo.Context) error { return a.GetSwarmServices(c) },
	"create":   func(a *AppManagement, c echo.Context) error { return a.CreateSwarmService(c) },
	"update":   func(a *AppManagement, c echo.Context) error { return a.UpdateSwarmService(c, "s1") },
	"rollback": func(a *AppManagement, c echo.Context) error { return a.RollbackSwarmService(c, "s1") },
	"remove":   func(a *AppManagement, c echo.Context) error { return a.RemoveSwarmService(c, "s1") },
	"deploy":   func(a *AppManagement, c echo.Context) error { return a.DeploySwarmStack(c) },
	"unstack":  func(a *AppManagement, c echo.Context) error { return a.RemoveSwarmStack(c, "site") },
	"logs": func(a *AppManagement, c echo.Context) error {
		return a.GetSwarmServiceLogs(c, "s1", codegen.GetSwarmServiceLogsParams{})
	},
	"rebalance": func(a *AppManagement, c echo.Context) error { return a.RebalanceSwarmService(c, "s1") },
}

func callSwarm(t *testing.T, owner bool, route swarmCall, body string) (int, map[string]any) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	request.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	if owner {
		request = internalRequest(t, request)
	} else {
		request.RemoteAddr = "203.0.113.5:40000"
		request.Header.Set("user_id", "2")
	}
	recorder := httptest.NewRecorder()
	assert.NilError(t, route(&AppManagement{}, echo.New().NewContext(request, recorder)))
	answer := map[string]any{}
	assert.NilError(t, json.Unmarshal(recorder.Body.Bytes(), &answer), recorder.Body.String())
	return recorder.Code, answer
}

func reasonOf(answer map[string]any) string {
	data, _ := answer["data"].(map[string]any)
	reason, _ := data["reason"].(string)
	return reason
}

func TestSwarmRoutesAreTheOwners(t *testing.T) {
	f := newFakeSwarm(t)
	for name, route := range swarmRoutes {
		code, _ := callSwarm(t, false, route, `{}`)
		assert.Equal(t, code, http.StatusForbidden, name)
	}
	assert.Equal(t, len(f.called("")), 0, "a refused caller reaches no engine")
}

func TestSwarmRoutesRefuseABoxThatManagesNoCluster(t *testing.T) {
	for _, c := range []struct {
		state           string
		manager, podman bool
		code            int
		reason          string
	}{
		{"inactive", false, false, http.StatusConflict, swarmNoCluster},
		{"active", false, false, http.StatusConflict, swarmNotManager},
		{"locked", false, false, http.StatusConflict, swarmNoCluster},
		{"inactive", false, true, http.StatusConflict, swarmPodman},
	} {
		f := newFakeSwarm(t)
		f.state, f.manager, f.podman = c.state, c.manager, c.podman
		for name, route := range swarmRoutes {
			code, answer := callSwarm(t, true, route, `{"name":"x","image":"y","file":"services: {}"}`)
			assert.Equal(t, code, c.code, name)
			assert.Equal(t, reasonOf(answer), c.reason, name)
		}
		assert.Equal(t, len(f.called("POST")), 0)
		assert.Equal(t, len(f.called("DELETE")), 0)
	}
}

func TestSwarmRoutesWhenDockerDoesNotAnswer(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close() // nothing listens there any more
	old := swarmClient
	t.Cleanup(func() { swarmClient = old })
	swarmClient = func() (*mobyclient.Client, error) {
		return mobyclient.New(mobyclient.WithHost("tcp://" + strings.TrimPrefix(server.URL, "http://")))
	}
	for name, route := range swarmRoutes {
		code, answer := callSwarm(t, true, route, `{}`)
		assert.Equal(t, code, http.StatusServiceUnavailable, name)
		assert.Equal(t, reasonOf(answer), swarmDockerMissing, name)
	}
}

func TestSwarmServicesListsTasksOnTheirBoxes(t *testing.T) {
	newFakeSwarm(t)
	code, answer := callSwarm(t, true, swarmRoutes["list"], "")
	assert.Equal(t, code, http.StatusOK)
	data, _ := json.Marshal(answer["data"])
	assert.Equal(t, string(data), `{"services":[`+
		`{"boxes":[],"can_rollback":false,"constraints":[],"cpu_limit":0,"env":{},"health":null,"id":"s2","image":"exporter:2","memory_limit":0,"mode":"global","name":"agent","ports":[],"replicas":3,"running":3,"stack":"","tasks":[],"update_message":"","update_order":"stop-first","update_state":"","updated_at":"0001-01-01T00:00:00Z"},`+
		`{"boxes":["box-a"],"can_rollback":true,"constraints":["node.labels.recasaos.box.id == box-a"],"cpu_limit":0,"env":{"A":"1"},"health":null,"id":"s1","image":"nginx:1@sha256:abc","memory_limit":0,"mode":"replicated","name":"web",`+
		`"ports":[{"mode":"ingress","protocol":"tcp","published":8080,"target":80}],"replicas":2,"running":1,"stack":"site",`+
		`"tasks":[{"box_id":"box-a","box_name":"Attic","desired_state":"running","error":"exit 1","id":"t1","image":"nginx:1@sha256:abc","message":"started","node_id":"n1","slot":1,"state":"failed","updated_at":"2026-12-25T10:00:00Z"}],`+
		`"update_message":"rolled back","update_order":"stop-first","update_state":"rollback_completed","updated_at":"0001-01-01T00:00:00Z"}]}`)
}

func TestCreateSwarmServiceRefusesABadForm(t *testing.T) {
	f := newFakeSwarm(t)
	for _, body := range []string{
		`{"name":"-bad","image":"nginx"}`,
		`{"name":"new"}`,
		`{"name":"new","image":"nginx","mode":"global","replicas":2}`,
		`{"name":"new","image":"nginx","mode":"job"}`,
		`{"name":"new","image":"nginx","ports":[{"target":0}]}`,
		`{"name":"new","image":"nginx","ports":[{"target":80,"protocol":"sctp"}]}`,
		`{"name":"new","image":"nginx","ports":[{"target":80,"published":80},{"target":81,"published":80}]}`,
		`{"name":"new","image":"nginx","env":{"1A":"x"}}`,
		`{"name":"new","image":"nginx","boxes":["box-z"]}`,
		`{"name":"new","image":"nginx","boxes":["n1"]}`, // a node id only names a node that is no box
		`not json`,
	} {
		code, _ := callSwarm(t, true, swarmRoutes["create"], body)
		assert.Equal(t, code, http.StatusBadRequest, body)
	}
	assert.Equal(t, len(f.called("POST /services/create")), 0)
}

func TestCreateSwarmServiceOnOneBox(t *testing.T) {
	f := newFakeSwarm(t)
	code, answer := callSwarm(t, true, swarmRoutes["create"],
		`{"name":"web2","image":"nginx","replicas":3,"boxes":["box-b"],"env":{"B":"2","A":"1"},"ports":[{"published":8081,"target":80,"mode":"host"}]}`)
	assert.Equal(t, code, http.StatusOK, answer)
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/create", &spec)
	assert.Equal(t, spec.Name, "web2")
	assert.Equal(t, *spec.Mode.Replicated.Replicas, uint64(3))
	assert.DeepEqual(t, spec.TaskTemplate.Placement.Constraints, []string{"node.labels.recasaos.box.id==box-b"})
	assert.DeepEqual(t, spec.TaskTemplate.ContainerSpec.Env, []string{"A=1", "B=2"})
	assert.DeepEqual(t, spec.EndpointSpec.Ports, []swarm.PortConfig{{PublishedPort: 8081, TargetPort: 80, Protocol: "tcp", PublishMode: "host"}})
	// the registry was asked for the image's digest and platforms
	assert.Check(t, is.Len(f.called("GET /distribution/"), 1))
	data := answer["data"].(map[string]any)
	assert.Equal(t, data["id"], "new-service")
}

func TestCreateSwarmServiceRefusesANameTaken(t *testing.T) {
	f := newFakeSwarm(t)
	code, answer := callSwarm(t, true, swarmRoutes["create"], `{"name":"web","image":"nginx","boxes":["box-a","box-b"]}`)
	assert.Equal(t, code, http.StatusConflict)
	assert.Equal(t, reasonOf(answer), "conflict")
	// the label of the service that has the name is left alone
	assert.Check(t, is.Len(f.called("POST /nodes/"), 0))
}

func TestCreateSwarmServiceOnSeveralBoxesLabelsTheirNodes(t *testing.T) {
	f := newFakeSwarm(t)
	f.nodes[2].Spec.Labels[nodeAllow+"agent2"] = "true" // left by an earlier service of that name
	code, _ := callSwarm(t, true, swarmRoutes["create"], `{"name":"agent2","image":"exporter","mode":"global","boxes":["box-a","box-b"]}`)
	assert.Equal(t, code, http.StatusOK)
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/create", &spec)
	assert.Assert(t, spec.Mode.Global != nil)
	// a box that joins later has no such label: it is none of them
	assert.DeepEqual(t, spec.TaskTemplate.Placement.Constraints, []string{"node.labels.recasaos.service.agent2==true"})
	assert.Equal(t, spec.Labels[serviceBoxes], "box-a,box-b")
	assert.DeepEqual(t, f.called("POST /nodes/"), []string{"POST /nodes/n1/update?version=0", "POST /nodes/n2/update?version=0", "POST /nodes/n3/update?version=0"})
	assert.Equal(t, f.nodes[0].Spec.Labels[nodeAllow+"agent2"], "true")
	assert.Equal(t, f.nodes[1].Spec.Labels[nodeAllow+"agent2"], "true")
	assert.Equal(t, f.nodes[2].Spec.Labels[nodeAllow+"agent2"], "")
	// the box labels stay
	assert.Equal(t, f.nodes[0].Spec.Labels[nodeBoxID], "box-a")
}

func TestCreateSwarmServiceThatFailsTakesItsNodeLabelsOff(t *testing.T) {
	f := newFakeSwarm(t)
	f.createErr = http.StatusBadRequest
	code, _ := callSwarm(t, true, swarmRoutes["create"], `{"name":"agent3","image":"exporter","mode":"global","boxes":["box-a","box-b"]}`)
	assert.Equal(t, code, http.StatusBadRequest)
	assert.Equal(t, len(f.called("POST /services/create")), 1)
	for _, node := range f.nodes {
		_, set := node.Spec.Labels[nodeAllow+"agent3"]
		assert.Assert(t, !set, node.ID)
	}
	// the box labels stay
	assert.Equal(t, f.nodes[0].Spec.Labels[nodeBoxID], "box-a")
}

func TestCreateSwarmServiceOnANodeThatIsNoBox(t *testing.T) {
	f := newFakeSwarm(t)
	code, _ := callSwarm(t, true, swarmRoutes["create"], `{"name":"web3","image":"nginx","boxes":["n3"]}`)
	assert.Equal(t, code, http.StatusOK)
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/create", &spec)
	assert.DeepEqual(t, spec.TaskTemplate.Placement.Constraints, []string{"node.id==n3"})
	assert.DeepEqual(t, boxesOf(spec), []string{"n3"})

	code, _ = callSwarm(t, true, swarmRoutes["create"], `{"name":"web4","image":"nginx","boxes":["n3","box-b"]}`)
	assert.Equal(t, code, http.StatusOK)
	assert.Equal(t, f.nodes[0].Spec.Labels[nodeAllow+"web4"], "")
	assert.Equal(t, f.nodes[1].Spec.Labels[nodeAllow+"web4"], "true")
	assert.Equal(t, f.nodes[2].Spec.Labels[nodeAllow+"web4"], "true")
}

func TestUpdateSwarmServiceRollsTheSpecOver(t *testing.T) {
	f := newFakeSwarm(t)
	code, answer := callSwarm(t, true, swarmRoutes["update"], `{"image":"nginx:2","env":{"C":"3"},"ports":[{"published":9090,"target":80}],"replicas":5}`)
	assert.Equal(t, code, http.StatusOK, answer)
	assert.DeepEqual(t, f.called("POST /services/s1/update"), []string{"POST /services/s1/update?version=7"})
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/s1/update", &spec)
	assert.Equal(t, strings.Split(spec.TaskTemplate.ContainerSpec.Image, "@")[0], "nginx:2")
	assert.DeepEqual(t, spec.TaskTemplate.ContainerSpec.Env, []string{"C=3"})
	assert.Equal(t, spec.EndpointSpec.Ports[0].PublishedPort, uint32(9090))
	assert.Equal(t, *spec.Mode.Replicated.Replicas, uint64(5))
	// what was not asked stays
	assert.DeepEqual(t, spec.TaskTemplate.Placement.Constraints, []string{"node.labels.recasaos.box.id == box-a"})
}

func TestScaleSwarmServiceKeepsTheImage(t *testing.T) {
	f := newFakeSwarm(t)
	code, _ := callSwarm(t, true, swarmRoutes["update"], `{"replicas":0}`)
	assert.Equal(t, code, http.StatusOK)
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/s1/update", &spec)
	assert.Equal(t, spec.TaskTemplate.ContainerSpec.Image, "nginx:1@sha256:abc")
	assert.Equal(t, *spec.Mode.Replicated.Replicas, uint64(0))
	assert.Check(t, is.Len(f.called("GET /distribution/"), 0))
}

func TestUpdateSwarmServiceRefusals(t *testing.T) {
	f := newFakeSwarm(t)
	code, _ := callSwarm(t, true, swarmRoutes["update"], `{}`)
	assert.Equal(t, code, http.StatusBadRequest)
	code, answer := callSwarm(t, true, func(a *AppManagement, c echo.Context) error { return a.UpdateSwarmService(c, "s2") }, `{"replicas":2}`)
	assert.Equal(t, code, http.StatusConflict)
	assert.Equal(t, reasonOf(answer), "not_replicated")
	code, _ = callSwarm(t, true, func(a *AppManagement, c echo.Context) error { return a.UpdateSwarmService(c, "nope") }, `{"replicas":2}`)
	assert.Equal(t, code, http.StatusNotFound)
	f.updateErr = http.StatusInternalServerError
	code, answer = callSwarm(t, true, swarmRoutes["update"], `{"replicas":2}`)
	assert.Equal(t, code, http.StatusConflict)
	assert.Equal(t, reasonOf(answer), "changed")
}

func TestRollbackSwarmService(t *testing.T) {
	f := newFakeSwarm(t)
	code, _ := callSwarm(t, true, swarmRoutes["rollback"], "")
	assert.Equal(t, code, http.StatusOK)
	assert.DeepEqual(t, f.called("POST /services/s1/update"), []string{"POST /services/s1/update?rollback=previous&version=7"})
	code, answer := callSwarm(t, true, func(a *AppManagement, c echo.Context) error { return a.RollbackSwarmService(c, "s2") }, "")
	assert.Equal(t, code, http.StatusConflict)
	assert.Equal(t, reasonOf(answer), "no_previous_spec")
}

func TestRemoveSwarmService(t *testing.T) {
	f := newFakeSwarm(t)
	code, _ := callSwarm(t, true, swarmRoutes["remove"], "")
	assert.Equal(t, code, http.StatusOK)
	assert.DeepEqual(t, f.called("DELETE"), []string{"DELETE /services/s1"})
	assert.Check(t, is.Len(f.called("POST /nodes/"), 0))
	code, _ = callSwarm(t, true, swarmRoutes["remove"], "")
	assert.Equal(t, code, http.StatusNotFound)
}

func TestRemoveSwarmServiceOfSeveralBoxesTakesItsLabelOff(t *testing.T) {
	f := newFakeSwarm(t)
	f.services[1].Spec.Labels = map[string]string{serviceBoxes: "box-a,box-b"}
	f.nodes[0].Spec.Labels[nodeAllow+"agent"] = "true"
	f.nodes[1].Spec.Labels[nodeAllow+"agent"] = "true"
	code, answer := callSwarm(t, true, func(a *AppManagement, c echo.Context) error { return a.RemoveSwarmService(c, "agent") }, "")
	assert.Equal(t, code, http.StatusOK)
	assert.DeepEqual(t, answer["data"], map[string]any{"id": "s2", "left": []any{}})
	assert.DeepEqual(t, f.called("POST /nodes/"), []string{"POST /nodes/n1/update?version=0", "POST /nodes/n2/update?version=0"})
	assert.Equal(t, f.nodes[0].Spec.Labels[nodeAllow+"agent"], "")
}

func deployBody(t *testing.T, name, file string) string {
	t.Helper()
	body, err := json.Marshal(stackDeploy{Name: name, File: file})
	assert.NilError(t, err)
	return string(body)
}

func TestDeploySwarmStackRefusesWhatSwarmWouldDropOrWhatReadsTheBox(t *testing.T) {
	for file, want := range map[string]string{
		"services:\n  a:\n    image: x\n    container_name: a\n":                                                       "container_name",
		"services:\n  a:\n    image: x\n    privileged: true\n":                                                        "privileged",
		"services:\n  a:\n    image: x\n    restart: \"no\"\n":                                                         "restart",
		"services:\n  a:\n    image: x\n    devices: [\"/dev/dri\"]\n":                                                 "devices",
		"services:\n  a:\n    image: x\n    network_mode: host\n":                                                      "network_mode",
		"services:\n  a:\n    image: x\n    tmpfs: /run\n":                                                             "tmpfs",
		"services:\n  a:\n    image: x\n    labels: [\"${L:-com.docker.compose.project=x}\"]\n":                        "labels",
		"services:\n  a:\n    image: x\n    ports: [\"127.0.0.1:8080:80\"]\n":                                          "ports",
		"services:\n  a:\n    image: x\n    ports: [\"${IP:-127.0.0.1}:8080:80\"]\n":                                   "ports",
		"services:\n  a:\n    image: x\n    ports: [\"[::1]:8080:80\"]\n":                                              "ports",
		"services:\n  a:\n    image: x\n    networks:\n      n:\n        ipv4_address: 10.0.0.9\nnetworks:\n  n: {}\n": "networks.n.ipv4_address",
		"services:\n  a:\n    build: .\n":                                                                              "build",
		"services:\n  a:\n    image: x\n    env_file: /etc/shadow\n":                                                   "env_file",
		"services:\n  a:\n    image: x\n    volumes: [\"/:/host\"]\n":                                                  "volumes",
		"services:\n  a:\n    image: x\n    volumes: [\"./data:/data\"]\n":                                             "volumes",
		"services:\n  a:\n    image: x\n    labels: {com.docker.compose.project: jellyfin}\n":                          "labels",
		"services:\n  a:\n    image: x\n    deploy:\n      labels: [\"com.docker.compose.service=a\"]\n":               "labels",
		"services:\n  a:\n    image: x\nsecrets:\n  s:\n    file: /etc/shadow\n":                                       "secrets.s.file",
		"services:\n  a:\n    image: x\nvolumes:\n  v:\n    driver_opts: {type: none, o: bind, device: /}\n":           "volumes.v.driver_opts",
	} {
		f := newFakeSwarm(t)
		code, answer := callSwarm(t, true, swarmRoutes["deploy"], deployBody(t, "site", file))
		assert.Equal(t, code, http.StatusBadRequest, file)
		assert.Equal(t, reasonOf(answer), "refused_keys", file)
		refused := answer["data"].(map[string]any)["refused"].([]any)
		assert.Equal(t, refused[0].(map[string]any)["key"], want, file)
		assert.Equal(t, len(f.called("POST")), 0, file)
	}
}

func TestDeploySwarmStackAnswersTheLoadersRefusal(t *testing.T) {
	newFakeSwarm(t)
	for _, body := range []string{
		deployBody(t, "Site", "services:\n  a:\n    image: x\n"),
		deployBody(t, "site", ""),
		deployBody(t, "site", "services: ["),
		deployBody(t, "site", "services:\n  a:\n    image: x\n    ports:\n      - published: \"80\"\n        target: 80\n"),
		deployBody(t, "site", "services: {}\n"),
	} {
		code, _ := callSwarm(t, true, swarmRoutes["deploy"], body)
		assert.Equal(t, code, http.StatusBadRequest, body)
	}
}

func TestDeploySwarmStackTakesPortsOnEveryAddress(t *testing.T) {
	for _, ports := range []string{`["8080:80"]`, `["0.0.0.0:8080:80"]`, `["80"]`, `[{target: 80, published: 8080}]`} {
		newFakeSwarm(t)
		code, answer := callSwarm(t, true, swarmRoutes["deploy"], deployBody(t, "site", "services:\n  a:\n    image: x\n    ports: "+ports+"\n"))
		assert.Equal(t, code, http.StatusOK, "%s: %v", ports, answer)
	}
}

func TestDeploySwarmStackMakesNothingWhenAnExternalNetworkIsMissing(t *testing.T) {
	f := newFakeSwarm(t)
	file := "services:\n  a:\n    image: x\n    networks: [proxy, own]\nnetworks:\n  proxy:\n    external: true\n  own: {}\n"
	code, answer := callSwarm(t, true, swarmRoutes["deploy"], deployBody(t, "site", file))
	assert.Equal(t, code, http.StatusBadRequest, answer)
	assert.Check(t, strings.Contains(answer["message"].(string), "proxy"), answer)
	assert.Equal(t, len(f.called("POST")), 0)
}

func TestDeploySwarmStackCreatesItsNetworkAndServices(t *testing.T) {
	f := newFakeSwarm(t)
	file := "services:\n  app:\n    image: nginx:${TAG:-1}\n    restart: unless-stopped\n    depends_on: [db]\n    ports: [\"8088:80\"]\n  db:\n    image: postgres\n"
	code, answer := callSwarm(t, true, swarmRoutes["deploy"], deployBody(t, "blog", file))
	assert.Equal(t, code, http.StatusOK, answer)
	data, _ := json.Marshal(answer["data"])
	assert.Equal(t, string(data), `{"ignored":[{"key":"depends_on","service":"app","why":"Swarm starts every service at once and restarts the ones that fail"},`+
		`{"key":"restart","service":"app","why":"Swarm restarts a stopped task by itself: deploy.restart_policy sets how"}],`+
		`"name":"blog","services":["blog_app","blog_db"],"variables":["TAG"]}`)
	var network struct {
		Name    string
		Driver  string
		Options map[string]string
		Labels  map[string]string
	}
	f.body(t, "POST /networks/create", &network)
	assert.Equal(t, network.Name, "blog_default")
	assert.Equal(t, network.Driver, "overlay")
	assert.Equal(t, network.Options[stackMTU], "1280")
	assert.Equal(t, network.Labels[stackNamespace], "blog")
	assert.Check(t, is.Len(f.called("POST /services/create"), 2))
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/create", &spec)
	assert.Equal(t, spec.Labels[stackNamespace], "blog")
}

func TestDeploySwarmStackUpdatesTheStackOfThatName(t *testing.T) {
	f := newFakeSwarm(t)
	f.services[0].Spec.Name = "site_web"
	f.services[0].Spec.Labels["com.docker.stack.image"] = "nginx:1"
	f.networks = []map[string]any{{"Name": "site_default", "Id": "net1", "Labels": map[string]string{stackNamespace: "site"}}}
	code, answer := callSwarm(t, true, swarmRoutes["deploy"], deployBody(t, "site", "services:\n  web:\n    image: nginx:1\n"))
	assert.Equal(t, code, http.StatusOK, answer)
	assert.Check(t, is.Len(f.called("POST /networks/create"), 0))
	assert.Check(t, is.Len(f.called("POST /services/create"), 0))
	assert.DeepEqual(t, f.called("POST /services/s1/update"), []string{"POST /services/s1/update?version=7"})
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/s1/update", &spec)
	// the same image as written: the digest of the last deploy stays, so no task rolls over
	assert.Equal(t, spec.TaskTemplate.ContainerSpec.Image, "nginx:1@sha256:abc")
}

func TestRemoveSwarmStack(t *testing.T) {
	f := newFakeSwarm(t)
	old := networkWait
	t.Cleanup(func() { networkWait = old })
	networkWait = 5 * time.Second
	f.networks = []map[string]any{{"Name": "site_default", "Id": "net1", "Labels": map[string]string{stackNamespace: "site"}}}
	f.busy = 1
	code, answer := callSwarm(t, true, swarmRoutes["unstack"], "")
	assert.Equal(t, code, http.StatusOK, answer)
	assert.DeepEqual(t, f.called("DELETE"), []string{"DELETE /services/s1", "DELETE /networks/net1", "DELETE /networks/net1"})
	assert.DeepEqual(t, answer["data"], map[string]any{"name": "site", "left": []any{}})
	assert.Check(t, strings.Contains(f.called("GET /services")[0], "com.docker.stack.namespace%3Dsite"))

	f.services, f.networks = nil, nil
	code, _ = callSwarm(t, true, swarmRoutes["unstack"], "")
	assert.Equal(t, code, http.StatusNotFound)
}
