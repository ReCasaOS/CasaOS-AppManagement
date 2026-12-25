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
// "<time> <k=v,k=v> <text>". A line that is not so (an error of the engine) stays text.
func parseLogLine(line *swarmLogLine) {
	stamp, rest, ok := strings.Cut(line.Text, " ")
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if !ok || err != nil {
		return
	}
	details, text, _ := strings.Cut(rest, " ")
	line.Time, line.Text = at.UTC().Format(time.RFC3339Nano), text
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
	limited := &io.LimitedReader{R: stream, N: swarmLogBytes}
	if s.Spec.TaskTemplate.ContainerSpec != nil && s.Spec.TaskTemplate.ContainerSpec.TTY {
		// a service with a terminal writes one raw stream
		var raw bytes.Buffer
		_, err = io.Copy(&raw, limited)
		_, _ = logSink{&lines, "stdout"}.Write(raw.Bytes())
	} else {
		_, err = stdcopy.StdCopy(logSink{&lines, "stdout"}, logSink{&lines, "stderr"}, limited)
	}
	complete, truncated := true, limited.N <= 0
	switch {
	case truncated:
		// past the size, StdCopy drops a frame cut in its middle; a raw stream's last line may be cut
		if raw := s.Spec.TaskTemplate.ContainerSpec; raw != nil && raw.TTY && len(lines) > 0 {
			lines = lines[:len(lines)-1]
		}
	case read.Err() != nil:
		complete = false // the time ran out: what came is answered
	case err != nil && !errors.Is(err, io.EOF):
		// an error the engine wrote in the stream (a task it could not read): said as a line of its own
		complete = false
		lines = append(lines, swarmLogLine{Stream: "error", Text: err.Error()})
	}

	byNode := map[string][2]string{}
	for _, node := range nodes.Items {
		byNode[node.ID] = [2]string{node.Spec.Labels[nodeBoxID], node.Spec.Labels[nodeBoxName]}
	}
	for i := range lines {
		parseLogLine(&lines[i])
		box := byNode[lines[i].NodeID]
		lines[i].BoxID, lines[i].BoxName = box[0], box[1]
	}
	// RFC 3339 in UTC with nanoseconds sorts as text; a line without time keeps its place first
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].Time < lines[j].Time })
	if len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}

	return ctx.JSON(http.StatusOK, map[string]any{"data": map[string]any{"lines": lines, "complete": complete, "truncated": truncated}})
}

// RebalanceSwarmService restarts the tasks of a service one by one: Swarm places them again
// on the boxes there are now.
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
