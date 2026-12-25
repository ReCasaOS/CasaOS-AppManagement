package v2

import (
	"encoding/binary"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/labstack/echo/v4"
	dockercontainer "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/swarm"
	"gotest.tools/v3/assert"
)

func TestCreateSwarmServiceUpdatesStartFirstAndRollsBackByItself(t *testing.T) {
	f := newFakeSwarm(t)
	code, answer := callSwarm(t, true, swarmRoutes["create"],
		`{"name":"new","image":"nginx","ports":[{"published":8081,"target":80}],"health":{"test":"curl -f localhost","interval":10,"timeout":3,"start_period":20,"retries":4},"memory_limit":268435456,"cpu_limit":0.5}`)
	assert.Equal(t, code, http.StatusOK, answer)
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/create", &spec)
	assert.DeepEqual(t, *spec.UpdateConfig, swarm.UpdateConfig{Parallelism: 1, Order: "start-first", FailureAction: "rollback"})
	assert.DeepEqual(t, *spec.RollbackConfig, swarm.UpdateConfig{Parallelism: 1, Order: "start-first"})
	assert.DeepEqual(t, *spec.TaskTemplate.ContainerSpec.Healthcheck, dockercontainer.HealthConfig{
		Test: []string{"CMD-SHELL", "curl -f localhost"}, Interval: 10 * time.Second, Timeout: 3 * time.Second, StartPeriod: 20 * time.Second, Retries: 4,
	})
	assert.DeepEqual(t, *spec.TaskTemplate.Resources.Limits, swarm.Limit{MemoryBytes: 268435456, NanoCPUs: 500000000})
	assert.Assert(t, spec.TaskTemplate.Resources.Reservations == nil, "no reservation")
}

func TestCreateSwarmServiceWithAHostPortStopsFirst(t *testing.T) {
	f := newFakeSwarm(t)
	code, _ := callSwarm(t, true, swarmRoutes["create"], `{"name":"new","image":"nginx","ports":[{"published":8081,"target":80,"mode":"host"}]}`)
	assert.Equal(t, code, http.StatusOK)
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/create", &spec)
	assert.Equal(t, spec.UpdateConfig.Order, swarm.UpdateOrderStopFirst)
	assert.Equal(t, spec.UpdateConfig.FailureAction, swarm.UpdateFailureActionRollback)
	assert.Equal(t, spec.RollbackConfig.Order, swarm.UpdateOrderStopFirst)
	// no check, no limit: the image's own check, no resources
	assert.Assert(t, spec.TaskTemplate.ContainerSpec.Healthcheck == nil)
	assert.Assert(t, spec.TaskTemplate.Resources == nil)
}

func TestCreateSwarmServiceRefusesBadChecksAndLimits(t *testing.T) {
	f := newFakeSwarm(t)
	for _, body := range []string{
		`{"name":"new","image":"nginx","health":{"interval":5}}`,
		`{"name":"new","image":"nginx","health":{"test":"true","interval":90000}}`,
		`{"name":"new","image":"nginx","memory_limit":1000}`,
		`{"name":"new","image":"nginx","memory_limit":-1}`,
		`{"name":"new","image":"nginx","cpu_limit":0.001}`,
		`{"name":"new","image":"nginx","cpu_limit":2000}`,
	} {
		code, _ := callSwarm(t, true, swarmRoutes["create"], body)
		assert.Equal(t, code, http.StatusBadRequest, body)
	}
	assert.Equal(t, len(f.called("POST")), 0)
}

func TestUpdateSwarmServiceOrder(t *testing.T) {
	f := newFakeSwarm(t)
	f.services[0].Spec.UpdateConfig = &swarm.UpdateConfig{Parallelism: 2, Order: "start-first", FailureAction: "rollback", Delay: time.Second}
	code, _ := callSwarm(t, true, swarmRoutes["update"], `{"update_order":"stop-first"}`)
	assert.Equal(t, code, http.StatusOK)
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/s1/update", &spec)
	// the order changes, the rest of the settings stay; a rollback that had none gets the order
	assert.DeepEqual(t, *spec.UpdateConfig, swarm.UpdateConfig{Parallelism: 2, Order: "stop-first", FailureAction: "rollback", Delay: time.Second})
	assert.DeepEqual(t, *spec.RollbackConfig, swarm.UpdateConfig{Parallelism: 1, Order: "stop-first"})

	code, answer := callSwarm(t, true, swarmRoutes["update"], `{"update_order":"sideways"}`)
	assert.Equal(t, code, http.StatusBadRequest, answer)
}

func TestUpdateSwarmServiceWithAHostPort(t *testing.T) {
	f := newFakeSwarm(t)
	f.services[0].Spec.UpdateConfig = &swarm.UpdateConfig{Parallelism: 1, Order: "start-first", FailureAction: "rollback"}
	f.services[0].Spec.RollbackConfig = &swarm.UpdateConfig{Parallelism: 1, Order: "start-first"}

	// asked start-first with a host port: refused, nothing sent
	code, answer := callSwarm(t, true, swarmRoutes["update"], `{"ports":[{"published":80,"target":80,"mode":"host"}],"update_order":"start-first"}`)
	assert.Equal(t, code, http.StatusConflict)
	assert.Equal(t, reasonOf(answer), "host_port")
	assert.Equal(t, len(f.called("POST /services/s1/update")), 0)

	// a host port put on a start-first service: it now stops first, and the answer says so
	code, answer = callSwarm(t, true, swarmRoutes["update"], `{"ports":[{"published":80,"target":80,"mode":"host"}]}`)
	assert.Equal(t, code, http.StatusOK, answer)
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/s1/update", &spec)
	assert.Equal(t, spec.UpdateConfig.Order, swarm.UpdateOrderStopFirst)
	assert.Equal(t, spec.UpdateConfig.FailureAction, swarm.UpdateFailureActionRollback)
	assert.Equal(t, spec.RollbackConfig.Order, swarm.UpdateOrderStopFirst)
	data, _ := answer["data"].(map[string]any)
	assert.Equal(t, len(data["warnings"].([]any)), 1)

	// a service already on a host port is refused start-first too
	f.services[0].Spec.EndpointSpec = &swarm.EndpointSpec{Ports: []swarm.PortConfig{{TargetPort: 80, PublishedPort: 80, PublishMode: "host"}}}
	code, answer = callSwarm(t, true, swarmRoutes["update"], `{"update_order":"start-first"}`)
	assert.Equal(t, code, http.StatusConflict)
	assert.Equal(t, reasonOf(answer), "host_port")
}

func TestUpdateSwarmServiceHealthAndLimits(t *testing.T) {
	f := newFakeSwarm(t)
	f.services[0].Spec.TaskTemplate.Resources = &swarm.ResourceRequirements{Limits: &swarm.Limit{Pids: 100, MemoryBytes: 1 << 30}}
	code, answer := callSwarm(t, true, swarmRoutes["update"], `{"health":{"test":"pg_isready","retries":2},"cpu_limit":1.25}`)
	assert.Equal(t, code, http.StatusOK, answer)
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/s1/update", &spec)
	assert.DeepEqual(t, spec.TaskTemplate.ContainerSpec.Healthcheck.Test, []string{"CMD-SHELL", "pg_isready"})
	assert.Equal(t, spec.TaskTemplate.ContainerSpec.Healthcheck.Retries, 2)
	// what was not asked stays
	assert.DeepEqual(t, *spec.TaskTemplate.Resources.Limits, swarm.Limit{Pids: 100, MemoryBytes: 1 << 30, NanoCPUs: 1250000000})

	// test empty: back to the image's own check; 0: the limit is taken off
	f.services[0].Spec.TaskTemplate.ContainerSpec.Healthcheck = &dockercontainer.HealthConfig{Test: []string{"CMD-SHELL", "true"}}
	code, _ = callSwarm(t, true, swarmRoutes["update"], `{"health":{"test":""},"memory_limit":0,"cpu_limit":0}`)
	assert.Equal(t, code, http.StatusOK)
	spec = swarm.ServiceSpec{}
	f.body(t, "POST /services/s1/update", &spec)
	assert.Assert(t, spec.TaskTemplate.ContainerSpec.Healthcheck == nil)
	assert.DeepEqual(t, *spec.TaskTemplate.Resources.Limits, swarm.Limit{Pids: 100})

	for _, body := range []string{`{"health":{"retries":3}}`, `{"memory_limit":5}`, `{"cpu_limit":-1}`} {
		code, _ = callSwarm(t, true, swarmRoutes["update"], body)
		assert.Equal(t, code, http.StatusBadRequest, body)
	}
}

func TestSwarmServicesListAnswersTheNewSettings(t *testing.T) {
	f := newFakeSwarm(t)
	web := &f.services[0].Spec
	web.UpdateConfig = &swarm.UpdateConfig{Order: "start-first"}
	web.TaskTemplate.ContainerSpec.Healthcheck = &dockercontainer.HealthConfig{Test: []string{"CMD-SHELL", "curl -f localhost"}, Interval: 10 * time.Second, Retries: 3}
	web.TaskTemplate.Resources = &swarm.ResourceRequirements{Limits: &swarm.Limit{MemoryBytes: 512 << 20, NanoCPUs: 1500000000}}
	f.services[1].Spec.TaskTemplate.ContainerSpec.Healthcheck = &dockercontainer.HealthConfig{Test: []string{"NONE"}}
	code, answer := callSwarm(t, true, swarmRoutes["list"], "")
	assert.Equal(t, code, http.StatusOK)
	data, _ := json.Marshal(answer["data"])
	var list struct {
		Services []swarmService `json:"services"`
	}
	assert.NilError(t, json.Unmarshal(data, &list))
	agent, s1 := list.Services[0], list.Services[1]
	assert.Equal(t, s1.UpdateOrder, "start-first")
	assert.DeepEqual(t, *s1.Health, swarmHealth{Test: "curl -f localhost", Interval: 10, Retries: 3})
	assert.Equal(t, s1.MemoryLimit, int64(512<<20))
	assert.Equal(t, s1.CPULimit, 1.5)
	assert.Equal(t, agent.UpdateOrder, "stop-first")
	assert.Equal(t, agent.Health.Test, "NONE")
}

func TestHealthChecksReadBackAsTheySend(t *testing.T) {
	// a stack's exec form reads back quoted: sent back, it runs the same words
	read := healthOf(&dockercontainer.HealthConfig{Test: []string{"CMD", "sh", "-c", "a b", "it's"}})
	assert.Equal(t, read.Test, `sh -c 'a b' 'it'\''s'`)
	assert.Equal(t, healthOf(&dockercontainer.HealthConfig{Test: []string{"CMD-SHELL", "curl -f x || exit 1"}}).Test, "curl -f x || exit 1")
	// NONE turns the checks off; it is never a command
	sent, err := healthConfig(&swarmHealth{Test: "NONE"})
	assert.NilError(t, err)
	assert.DeepEqual(t, sent.Test, []string{"NONE"})
}

// frame is one message as the engine writes it to a multiplexed stream.
func frame(stream byte, text string) []byte {
	header := make([]byte, 8)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(text)))
	return append(header, text...)
}

func logLine(at, node, task, text string) string {
	return at + " com.docker.swarm.node.id=" + node + ",com.docker.swarm.service.id=s1,com.docker.swarm.task.id=" + task + " " + text + "\n"
}

func callLogs(t *testing.T, tail *int) (int, map[string]any) {
	return callSwarm(t, true, func(a *AppManagement, c echo.Context) error {
		return a.GetSwarmServiceLogs(c, "s1", codegen.GetSwarmServiceLogsParams{Tail: tail})
	}, "")
}

type logAnswer struct {
	Lines     []swarmLogLine `json:"lines"`
	Complete  bool           `json:"complete"`
	Truncated bool           `json:"truncated"`
}

func logsOf(t *testing.T, answer map[string]any) logAnswer {
	t.Helper()
	data, _ := json.Marshal(answer["data"])
	var out logAnswer
	assert.NilError(t, json.Unmarshal(data, &out))
	return out
}

func TestSwarmServiceLogsAreASnapshotOfAllItsTasks(t *testing.T) {
	f := newFakeSwarm(t)
	f.logs = append(append(append(
		frame(1, logLine("2026-12-25T10:00:02.000000000Z", "n1", "t1", "second")),
		frame(2, logLine("2026-12-25T10:00:01.000000000Z", "n3", "t2", "first, on stderr"))...),
		frame(1, logLine("2026-12-25T10:00:03.000000000Z", "n2", "t3", "third"))...),
		frame(1, "Error grabbing logs: a line of the engine\n")...)
	code, answer := callLogs(t, nil)
	assert.Equal(t, code, http.StatusOK, answer)
	assert.DeepEqual(t, f.called("GET /services/s1/logs"), []string{"GET /services/s1/logs?details=1&stderr=1&stdout=1&tail=200&timestamps=1"})
	logs := logsOf(t, answer)
	// the engine's own line has no time: it says a task could not be read
	assert.Assert(t, !logs.Complete && !logs.Truncated)
	got, _ := json.Marshal(logs.Lines)
	want, _ := json.Marshal([]swarmLogLine{
		{Stream: "error", Text: "Error grabbing logs: a line of the engine"},
		{Time: "2026-12-25T10:00:01Z", NodeID: "n3", TaskID: "t2", Stream: "stderr", Text: "first, on stderr"},
		{Time: "2026-12-25T10:00:02Z", NodeID: "n1", BoxID: "box-a", BoxName: "Attic", TaskID: "t1", Stream: "stdout", Text: "second"},
		{Time: "2026-12-25T10:00:03Z", NodeID: "n2", BoxID: "box-b", BoxName: "Basement", TaskID: "t3", Stream: "stdout", Text: "third"},
	})
	assert.Equal(t, string(got), string(want))

	// tail is per task on the engine's side: the answer keeps the last ones of all
	two := 2
	code, answer = callLogs(t, &two)
	assert.Equal(t, code, http.StatusOK)
	logs = logsOf(t, answer)
	// the two last lines of the tasks, after the engine's, which tail never cuts
	assert.Equal(t, len(logs.Lines), 3)
	assert.Equal(t, logs.Lines[0].Stream, "error")
	assert.Equal(t, logs.Lines[1].Text, "second")
	assert.Equal(t, logs.Lines[2].Text, "third")

	for _, bad := range []int{0, 1001} {
		code, _ = callLogs(t, &bad)
		assert.Equal(t, code, http.StatusBadRequest)
	}
	code, _ = callSwarm(t, true, func(a *AppManagement, c echo.Context) error {
		return a.GetSwarmServiceLogs(c, "nope", codegen.GetSwarmServiceLogsParams{})
	}, "")
	assert.Equal(t, code, http.StatusNotFound)
}

func TestSwarmServiceLogsOfANodeThatDoesNotAnswer(t *testing.T) {
	f := newFakeSwarm(t)
	old := swarmLogWait
	t.Cleanup(func() { swarmLogWait = old })
	swarmLogWait = 300 * time.Millisecond
	f.logs = frame(1, logLine("2026-12-25T10:00:02Z", "n1", "t1", "came in time"))
	f.logHang = true
	start := time.Now()
	code, answer := callLogs(t, nil)
	assert.Equal(t, code, http.StatusOK, answer)
	assert.Assert(t, time.Since(start) < 5*time.Second)
	logs := logsOf(t, answer)
	assert.Assert(t, !logs.Complete)
	assert.Equal(t, len(logs.Lines), 1)
	assert.Equal(t, logs.Lines[0].Text, "came in time")
}

func TestSwarmServiceLogsAreCutToTheirSize(t *testing.T) {
	f := newFakeSwarm(t)
	old := swarmLogBytes
	t.Cleanup(func() { swarmLogBytes = old })
	one := frame(1, logLine("2026-12-25T10:00:02Z", "n1", "t1", "a line"))
	swarmLogBytes = int64(len(one)*2 + 10)
	f.logs = append(append(append([]byte{}, one...), one...), one...)
	code, answer := callLogs(t, nil)
	assert.Equal(t, code, http.StatusOK)
	logs := logsOf(t, answer)
	assert.Assert(t, logs.Truncated)
	assert.Equal(t, len(logs.Lines), 2, "the frame cut in its middle is left out")
}

func TestSwarmServiceLogsThatEndJustAtTheirSize(t *testing.T) {
	f := newFakeSwarm(t)
	old := swarmLogBytes
	t.Cleanup(func() { swarmLogBytes = old })
	one := frame(1, logLine("2026-12-25T10:00:02Z", "n1", "t1", "a line"))
	f.logs = append(append([]byte{}, one...), one...)
	swarmLogBytes = int64(len(f.logs))
	_, answer := callLogs(t, nil)
	logs := logsOf(t, answer)
	assert.Assert(t, !logs.Truncated && logs.Complete)
	assert.Equal(t, len(logs.Lines), 2)
}

func TestSwarmServiceLogsOfAServiceWithATerminal(t *testing.T) {
	f := newFakeSwarm(t)
	f.services[0].Spec.TaskTemplate.ContainerSpec.TTY = true
	old := swarmLogBytes
	t.Cleanup(func() { swarmLogBytes = old })
	one := logLine("2026-12-25T10:00:02Z", "n1", "t1", "one")
	two := logLine("2026-12-25T10:00:03Z", "n1", "t1", "two")
	f.logs = []byte(one + two + "Error grabbing logs: rpc error\n" + logLine("2026-12-25T10:00:04Z", "n1", "t1", "four"))

	// cut just after a line: that line stays
	swarmLogBytes = int64(len(one + two))
	_, answer := callLogs(t, nil)
	logs := logsOf(t, answer)
	assert.Assert(t, logs.Truncated)
	assert.Equal(t, len(logs.Lines), 2)
	assert.Equal(t, logs.Lines[1].Text, "two")

	// cut in the middle of a line: that line is left out
	swarmLogBytes = int64(len(one) + 5)
	_, answer = callLogs(t, nil)
	assert.Equal(t, len(logsOf(t, answer).Lines), 1)

	// the engine's line in a raw stream: kept, and the read is said incomplete
	swarmLogBytes = old
	_, answer = callLogs(t, nil)
	logs = logsOf(t, answer)
	assert.Assert(t, !logs.Complete && !logs.Truncated)
	assert.Equal(t, logs.Lines[0].Stream, "error")
	assert.Equal(t, len(logs.Lines), 4)
}

func TestSwarmServiceLogsKeepTheEngineLinesPastTheTail(t *testing.T) {
	f := newFakeSwarm(t)
	f.logs = append(append(append(
		frame(1, logLine("2026-12-25T10:00:01Z", "n1", "t1", "one")),
		frame(1, "Error grabbing logs: rpc error\n")...),
		frame(2, logLine("2026-12-25T10:00:02Z", "n1", "t1", "two"))...),
		frame(3, "node n2 is not available")...)
	two := 2
	_, answer := callLogs(t, &two)
	logs := logsOf(t, answer)
	assert.Assert(t, !logs.Complete)
	// tail lines of the tasks, and both lines of the engine before them
	assert.Equal(t, len(logs.Lines), 4)
	assert.Equal(t, logs.Lines[0].Text, "Error grabbing logs: rpc error")
	assert.Equal(t, logs.Lines[1].Text, "error from daemon in stream: node n2 is not available")
	assert.Equal(t, logs.Lines[1].Stream, "error")
	assert.Equal(t, logs.Lines[2].Text, "one")
	assert.Equal(t, logs.Lines[3].Text, "two")
}

func TestSwarmServiceLogsSortByTimeNotByText(t *testing.T) {
	f := newFakeSwarm(t)
	f.logs = append(frame(1, logLine("2026-12-25T10:00:00.110000000Z", "n1", "t1", "newer")),
		frame(1, logLine("2026-12-25T10:00:00.100000000Z", "n1", "t2", "older"))...)
	one := 1
	_, answer := callLogs(t, &one)
	logs := logsOf(t, answer)
	assert.Equal(t, len(logs.Lines), 1)
	assert.Equal(t, logs.Lines[0].Text, "newer")
}

func TestSwarmServiceLogsWithAnErrorOfTheEngineInTheStream(t *testing.T) {
	f := newFakeSwarm(t)
	f.logs = append(frame(1, logLine("2026-12-25T10:00:02Z", "n1", "t1", "before")), frame(3, "node n2 is not available")...)
	code, answer := callLogs(t, nil)
	assert.Equal(t, code, http.StatusOK)
	logs := logsOf(t, answer)
	assert.Assert(t, !logs.Complete)
	assert.Equal(t, len(logs.Lines), 2)
	assert.Equal(t, logs.Lines[0].Stream, "error")
	assert.Equal(t, logs.Lines[0].Text, "error from daemon in stream: node n2 is not available")
}

func TestRebalanceSwarmServiceForcesAnUpdate(t *testing.T) {
	f := newFakeSwarm(t)
	f.services[0].Spec.TaskTemplate.ForceUpdate = 4
	code, answer := callSwarm(t, true, swarmRoutes["rebalance"], "")
	assert.Equal(t, code, http.StatusOK, answer)
	assert.DeepEqual(t, f.called("POST /services/s1/update"), []string{"POST /services/s1/update?version=7"})
	var spec swarm.ServiceSpec
	f.body(t, "POST /services/s1/update", &spec)
	assert.Equal(t, spec.TaskTemplate.ForceUpdate, uint64(5))
	// nothing else changes
	assert.Equal(t, spec.TaskTemplate.ContainerSpec.Image, "nginx:1@sha256:abc")

	code, _ = callSwarm(t, true, func(a *AppManagement, c echo.Context) error { return a.RebalanceSwarmService(c, "nope") }, "")
	assert.Equal(t, code, http.StatusNotFound)
	f.updateErr = http.StatusInternalServerError
	code, answer = callSwarm(t, true, swarmRoutes["rebalance"], "")
	assert.Equal(t, code, http.StatusConflict)
	assert.Equal(t, reasonOf(answer), "changed")
}
