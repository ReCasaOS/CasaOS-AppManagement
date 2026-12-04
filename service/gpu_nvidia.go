package service

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	client2 "github.com/docker/docker/client"
	"go.uber.org/zap"
)

const (
	nvidiaSMITimeout  = 3 * time.Second         // one `nvidia-smi -L`
	dockerInfoTimeout = 1500 * time.Millisecond // one Docker Info: with nvidia-smi's, within nvidiaProbeDeadline
	nvidiaStateTTL    = 5 * time.Second
	// an nvidia-smi that only answers by its timeout costs that timeout once a minute, not on every read
	nvidiaSMIHungTTL = 60 * time.Second
)

// nvidiaProbes are the real host probes; a variable so tests can replace them. Docker is reached
// the way the rest of the package does: a client from the environment, asked for its Info.
var nvidiaProbes = func() gpu.Probes {
	return gpu.Probes{
		LookPath: exec.LookPath,
		SMI: func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, nvidiaSMITimeout)
			defer cancel()
			err := exec.CommandContext(ctx, "nvidia-smi", "-L").Run()
			if ctx.Err() != nil {
				return ctx.Err() // killed by the timeout, not a failing driver
			}
			return err
		},
		Docker: func(ctx context.Context) (runtimes, devices []string, err error) {
			cli, err := client2.NewClientWithOpts(client2.FromEnv, client2.WithAPIVersionNegotiation())
			if err != nil {
				return nil, nil, err
			}
			defer cli.Close()
			ctx, cancel := context.WithTimeout(ctx, dockerInfoTimeout)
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
	ttl    time.Duration // how long state is kept
	kept   bool          // state is a ready kept over a run that could not answer, not an answer
	own    string        // with kept: that run's own answer
	cdi    bool          // with state: its run saw gpu.NvidiaCDIAll; a kept ready keeps its run's
	set    bool
	flight *nvidiaFlight
	// running is set while a probe goroutine is alive, abandoned or not; only that goroutine clears it
	running bool
}

// cachedNvidiaState is cachedNvidia's state alone.
func cachedNvidiaState(ctx context.Context, h gpu.Host, p gpu.Probes, now func() time.Time) string {
	state, _ := cachedNvidia(ctx, h, p, now)
	return state
}

// cachedNvidia keeps gpu.NvidiaState's answer, and whether the same run saw gpu.NvidiaCDIAll, for
// 5 s (60 s when nvidia-smi only stopped at its timeout), so a burst of starts runs the probes once:
// callers that arrive while a probe runs wait for it. The probe runs in its own goroutine under
// one overall deadline; at the deadline the answer is deadlineAnswer's, and is cached
// like any other, while the abandoned probe's late result is dropped. The mutex is never held across
// a probe.
func cachedNvidia(ctx context.Context, h gpu.Host, p gpu.Probes, now func() time.Time) (string, bool) {
	c := &nvidiaCache
	c.Lock()
	if c.set && now().Sub(c.at) < c.ttl {
		defer c.Unlock()
		return c.state, c.cdi
	}
	f := c.flight
	if f == nil && c.running {
		// an abandoned probe is still stuck: start nothing, repeat the timeout answer; a ready kept
		// at its deadline has had its one period, so the deadline's own answer takes over
		if c.kept {
			c.state, c.kept, c.cdi = c.own, false, false // own is never ready
		}
		c.at = now()
		defer c.Unlock()
		return c.state, c.cdi
	}
	if f == nil {
		c.running = true
		f = &nvidiaFlight{done: make(chan struct{})}
		c.flight = f
		// answered is false when the run could not read the host (the deadline, or Docker's Info
		// failing): then a previous ready is kept, so an update or a re-applied variable does not
		// re-create a running app without its card over a hiccup. up's retry without the request
		// is the net if that ready is wrong. Only an answered ready is kept, and for one period: the
		// next run that cannot answer gives its own state. byProbe clears the running marker in the same step, so a
		// cleared marker means the probe's answer was offered.
		resolve := func(state string, cdi, answered, byProbe bool, ttl time.Duration) (applied, kept bool) {
			c.Lock()
			if byProbe {
				c.running = false
			}
			if c.flight != f { // the deadline or the probe got here first
				c.Unlock()
				return false, false
			}
			kept = !answered && c.set && c.state == gpu.NvidiaReady && !c.kept && state != gpu.NvidiaReady
			c.own = state
			if kept {
				state, cdi = gpu.NvidiaReady, c.cdi
			}
			c.state, c.cdi, c.at, c.ttl, c.kept, c.set, c.flight = state, cdi, now(), ttl, kept, true, nil
			close(f.done)
			c.Unlock()
			if kept {
				logger.Warn("the NVIDIA probe could not answer, so its last answer, ready, is kept for one more period")
			}
			return true, kept
		}
		// what the probe learned of nvidia-smi so far, for the deadline's answer
		var smi atomic.Int32
		probes := p
		probes.LookPath = func(file string) (string, error) {
			path, err := p.LookPath(file)
			if file == "nvidia-smi" && err == nil {
				smi.Store(smiFound)
			} else if file == "nvidia-smi" {
				smi.Store(smiMissing)
			}
			return path, err
		}
		var smiTimedOut atomic.Bool
		probes.SMI = func(ctx context.Context) error {
			err := p.SMI(ctx)
			if err == nil {
				smi.Store(smiAnswered)
			}
			smiTimedOut.Store(errors.Is(err, context.DeadlineExceeded))
			return err
		}
		var dockerFailed, sawCDI atomic.Bool
		probes.Docker = func(ctx context.Context) ([]string, []string, error) {
			runtimes, devices, err := p.Docker(ctx)
			dockerFailed.Store(err != nil)
			sawCDI.Store(err == nil && gpu.HasCDIAll(devices))
			return runtimes, devices, err
		}
		// the probe runs under the first caller's ctx (only context.Background is passed today)
		deadline := nvidiaProbeDeadline // read once: the log below runs after the waiters are gone
		pctx, cancel := context.WithTimeout(ctx, deadline)
		timer := time.AfterFunc(deadline, func() {
			cancel()
			// nothing here may block: only what the probe goroutine already recorded
			resolve(deadlineAnswer(h, smi.Load()), false, false, false, nvidiaStateTTL)
			// once per probe run, after the waiters are released: the cached answer is reused silently
			logger.Warn("the NVIDIA probe did not answer within the deadline; AppManagement must be restarted if it stays stuck", zap.Duration("deadline", deadline))
		})
		go func() {
			state := gpu.NvidiaState(pctx, h, probes)
			timer.Stop()
			cancel()
			// an nvidia-smi timeout is no answer either: a previous ready is kept, for a minute like no_driver
			hung := smiTimedOut.Load()
			ttl := nvidiaStateTTL
			if hung {
				ttl = nvidiaSMIHungTTL
			}
			if applied, kept := resolve(state, sawCDI.Load(), !dockerFailed.Load() && !hung, true, ttl); applied && !kept && hung {
				logger.Warn("nvidia-smi did not answer within its timeout: apps start without the NVIDIA card meanwhile, asked again in a minute", zap.Duration("timeout", nvidiaSMITimeout))
			}
		}()
	}
	c.Unlock()

	<-f.done // closed by whichever of the probe and the deadline comes first
	c.Lock()
	defer c.Unlock()
	return c.state, c.cdi
}

// What the probe learned of nvidia-smi before the deadline; 0 is the lookup not finished.
const (
	smiFound int32 = iota + 1
	smiMissing
	smiAnswered
)

// deadlineAnswer is the state when the probe did not finish: nvidia-smi answered, so the driver is
// fine and Docker could not be read in time (not_configured); else no_driver when an NVIDIA card or
// nvidia-smi was seen; else none.
func deadlineAnswer(h gpu.Host, smi int32) string {
	switch {
	case smi == smiAnswered:
		return gpu.NvidiaNotConfigured
	case h.HasNVIDIACard() || smi == smiFound:
		return gpu.NvidiaNoDriver
	}
	return gpu.NvidiaNone
}

// asksNVIDIAItself reports whether the file already asks for the NVIDIA card: gpus:, a device
// reservation with the gpu capability or the nvidia driver, runtime: nvidia, or an nvidia.com/gpu
// CDI device.
func asksNVIDIAItself(s types.ServiceConfig) bool {
	if len(s.Gpus) > 0 || s.Runtime == "nvidia" || nvidiaCDIDevices(s) > 0 {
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
