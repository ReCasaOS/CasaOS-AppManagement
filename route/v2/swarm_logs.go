package v2

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/labstack/echo/v4"
	"github.com/moby/moby/api/pkg/stdcopy"
	mobyclient "github.com/moby/moby/client"
)

// How long and how much a snapshot of a service's logs reads: a node that does not answer
// cannot hold the request longer than swarmLogWait.
var (
	swarmLogWait  = 10 * time.Second
	swarmLogBytes = int64(4 << 20)
)

const (
	swarmLogTail    = 200
	swarmLogTailMax = 1000
)

type swarmLogLine struct {
	Time    string `json:"time"`
	NodeID  string `json:"node_id"`
	BoxID   string `json:"box_id"`
	BoxName string `json:"box_name"`
	TaskID  string `json:"task_id"`
	Stream  string `json:"stream"`
	Text    string `json:"text"`
	at      time.Time
}

// logSink keeps the frames of one stream in the order they come, with the other stream's.
type logSink struct {
	frames *[]swarmLogLine
	stream string
}

func (s logSink) Write(p []byte) (int, error) {
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		*s.frames = append(*s.frames, swarmLogLine{Stream: s.stream, Text: line})
	}

	return len(p), nil
}

// parseLogLine splits what the engine writes with timestamps and details:
// "<time> <k=v,k=v> <text>". Every line of a task has its time: a line without one is the
// engine's own (a task it could not read, written in the stream), and false is answered.
func parseLogLine(line *swarmLogLine) bool {
	stamp, rest, ok := strings.Cut(line.Text, " ")
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if !ok || err != nil {
		line.Stream = "error"
		return false
	}
	details, text, _ := strings.Cut(rest, " ")
	line.at, line.Time, line.Text = at, at.UTC().Format(time.RFC3339Nano), text
	for _, pair := range strings.Split(details, ",") {
		k, v, _ := strings.Cut(pair, "=")
		k, _ = url.QueryUnescape(k)
		v, _ = url.QueryUnescape(v)
		switch k {
		case "com.docker.swarm.node.id":
			line.NodeID = v
		case "com.docker.swarm.task.id":
			line.TaskID = v
		}
	}

	return true
}

// GetSwarmServiceLogs answers the last lines of all the tasks of a service: a snapshot, not a stream.
func (a *AppManagement) GetSwarmServiceLogs(ctx echo.Context, id codegen.SwarmServiceID, params codegen.GetSwarmServiceLogsParams) error {
	cli, err := swarmGate(ctx)
	if cli == nil {
		return err
	}
	defer cli.Close()
	tail := swarmLogTail
	if params.Tail != nil {
		tail = *params.Tail
	}
	if tail < 1 || tail > swarmLogTailMax {
		return badSwarmRequest(ctx, "tail is 1 to %d", swarmLogTailMax)
	}
	c := ctx.Request().Context()
	inspected, err := cli.ServiceInspect(c, id, mobyclient.ServiceInspectOptions{})
	if err != nil {
		return swarmError(ctx, err)
	}
	s := inspected.Service
	nodes, err := cli.NodeList(c, mobyclient.NodeListOptions{})
	if err != nil {
		return swarmError(ctx, err)
	}

	read, cancel := context.WithTimeout(c, swarmLogWait)
	defer cancel()
	// tail is per task on the engine's side: the lines of all of them are cut to tail below
	stream, err := cli.ServiceLogs(read, s.ID, mobyclient.ServiceLogsOptions{
		ShowStdout: true, ShowStderr: true, Timestamps: true, Details: true, Tail: strconv.Itoa(tail),
	})
	if err != nil {
		if read.Err() != nil && c.Err() == nil {
			return swarmAnswer(ctx, http.StatusGatewayTimeout, "the cluster did not answer in time", map[string]any{"reason": "timeout"})
		}
		return swarmError(ctx, err)
	}
	defer stream.Close()
	lines := []swarmLogLine{}
	// one byte past the size tells a stream cut from one that ends just there
	limited := &io.LimitedReader{R: stream, N: swarmLogBytes + 1}
	if s.Spec.TaskTemplate.ContainerSpec != nil && s.Spec.TaskTemplate.ContainerSpec.TTY {
		// a service with a terminal writes one raw stream
		var raw bytes.Buffer
		_, err = io.Copy(&raw, limited)
		text := raw.Bytes()
		if limited.N <= 0 {
			// the last line, cut in its middle, is left out
			text = text[:bytes.LastIndexByte(text, '\n')+1]
		}
		_, _ = logSink{&lines, "stdout"}.Write(text)
	} else {
		// past the size, StdCopy drops the frame it cut
		_, err = stdcopy.StdCopy(logSink{&lines, "stdout"}, logSink{&lines, "stderr"}, limited)
	}
	complete, truncated := true, limited.N <= 0
	if read.Err() != nil {
		complete = false // the time ran out: what came is answered
	} else if err != nil && !errors.Is(err, io.EOF) {
		// an error frame of the engine (a task it could not read)
		lines = append(lines, swarmLogLine{Stream: "error", Text: err.Error()})
	}

	byNode := map[string][2]string{}
	for _, node := range nodes.Items {
		byNode[node.ID] = [2]string{node.Spec.Labels[nodeBoxID], node.Spec.Labels[nodeBoxName]}
	}
	for i := range lines {
		if !parseLogLine(&lines[i]) {
			complete = false
		}
		box := byNode[lines[i].NodeID]
		lines[i].BoxID, lines[i].BoxName = box[0], box[1]
	}
	// the engine's own lines say why the answer is not complete: they come first and are never
	// cut; the lines of the tasks are, to tail
	engine, tasks := []swarmLogLine{}, []swarmLogLine{}
	for _, line := range lines {
		if line.Stream == "error" {
			engine = append(engine, line)
		} else {
			tasks = append(tasks, line)
		}
	}
	sort.SliceStable(tasks, func(i, j int) bool { return tasks[i].at.Before(tasks[j].at) })
	if len(tasks) > tail {
		tasks = tasks[len(tasks)-tail:]
	}
	lines = append(engine, tasks...)

	return ctx.JSON(http.StatusOK, map[string]any{"data": map[string]any{"lines": lines, "complete": complete, "truncated": truncated}})
}

// RebalanceSwarmService restarts the tasks of a service as its update settings say (one at a
// time for a service of the form): Swarm places them again on the boxes there are now.
func (a *AppManagement) RebalanceSwarmService(ctx echo.Context, id codegen.SwarmServiceID) error {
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
	spec := s.Spec
	spec.TaskTemplate.ForceUpdate++
	updated, err := cli.ServiceUpdate(c, s.ID, mobyclient.ServiceUpdateOptions{Version: s.Version, Spec: spec})
	if err != nil {
		return swarmError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, map[string]any{"data": map[string]any{"id": s.ID, "warnings": nonNil(updated.Warnings)}})
}
