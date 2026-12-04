package service

import (
	"context"
	"os/exec"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/compose-spec/compose-go/v2/types"
	client2 "github.com/docker/docker/client"
)

const (
	nvidiaSMITimeout = 3 * time.Second
	nvidiaStateTTL   = 5 * time.Second
)

// nvidiaProbes are the real host probes; a variable so tests can replace them. Docker is reached
// the way the rest of the package does: a client from the environment, asked for its Info.
var nvidiaProbes = func() gpu.Probes {
	return gpu.Probes{
		LookPath: exec.LookPath,
		SMI: func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, nvidiaSMITimeout)
			defer cancel()
			return exec.CommandContext(ctx, "nvidia-smi", "-L").Run()
		},
		Docker: func(ctx context.Context) (runtimes, devices []string, err error) {
			cli, err := client2.NewClientWithOpts(client2.FromEnv, client2.WithAPIVersionNegotiation())
			if err != nil {
				return nil, nil, err
			}
			defer cli.Close()
			ctx, cancel := context.WithTimeout(ctx, nvidiaSMITimeout)
			defer cancel()
			info, err := cli.Info(ctx)
			if err != nil {
				return nil, nil, err
			}
			for name := range info.Runtimes {
				runtimes = append(runtimes, name)
			}
			for _, d := range info.DiscoveredDevices {
				devices = append(devices, d.ID)
			}
			return runtimes, devices, nil
		},
	}
}

// nvidiaProbeDeadline bounds the whole NvidiaState run, whatever a probe does; a variable for tests.
var nvidiaProbeDeadline = 5 * time.Second

// nvidiaFlight is one probe run in progress; done is closed once its answer is cached.
type nvidiaFlight struct{ done chan struct{} }

var nvidiaCache struct {
	sync.Mutex
	state  string
	at     time.Time
	set    bool
	flight *nvidiaFlight
}

// cachedNvidiaState keeps gpu.NvidiaState's answer for 5 s, so a burst of starts runs the probes
// once: callers that arrive while a probe runs wait for it. The probe runs in its own goroutine under
// one overall deadline; at the deadline the answer is no_driver (NVIDIA seen) or none, and is cached
// like any other, while the abandoned probe's late result is dropped. The mutex is never held across
// a probe.
func cachedNvidiaState(ctx context.Context, h gpu.Host, p gpu.Probes, now func() time.Time) string {
	c := &nvidiaCache
	c.Lock()
	if c.set && now().Sub(c.at) < nvidiaStateTTL {
		defer c.Unlock()
		return c.state
	}
	f := c.flight
	if f == nil {
		f = &nvidiaFlight{done: make(chan struct{})}
		c.flight = f
		resolve := func(state string) {
			c.Lock()
			defer c.Unlock()
			if c.flight != f { // the deadline or the probe got here first
				return
			}
			c.state, c.at, c.set, c.flight = state, now(), true, nil
			close(f.done)
		}
		pctx, cancel := context.WithTimeout(ctx, nvidiaProbeDeadline)
		timer := time.AfterFunc(nvidiaProbeDeadline, func() {
			cancel()
			state := gpu.NvidiaNone
			if _, err := p.LookPath("nvidia-smi"); err == nil || h.HasNVIDIACard() {
				state = gpu.NvidiaNoDriver
			}
			resolve(state)
		})
		go func() {
			state := gpu.NvidiaState(pctx, h, p)
			timer.Stop()
			cancel()
			resolve(state)
		}()
	}
	c.Unlock()

	<-f.done // closed by whichever of the probe and the deadline comes first
	c.Lock()
	defer c.Unlock()
	return c.state
}

// asksNVIDIAItself reports whether the file already asks for the NVIDIA card: gpus:, a device
// reservation with the gpu capability or the nvidia driver, or runtime: nvidia.
func asksNVIDIAItself(s types.ServiceConfig) bool {
	if len(s.Gpus) > 0 || s.Runtime == "nvidia" {
		return true
	}
	if s.Deploy == nil || s.Deploy.Resources.Reservations == nil {
		return false
	}
	for _, d := range s.Deploy.Resources.Reservations.Devices {
		if d.Driver == "nvidia" {
			return true
		}
		for _, c := range d.Capabilities {
			if c == "gpu" {
				return true
			}
		}
	}
	return false
}
