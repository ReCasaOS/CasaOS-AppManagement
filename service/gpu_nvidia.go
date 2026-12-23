package service

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/gpu"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"go.uber.org/zap"
)

const (
	nvidiaSMITimeout  = 3 * time.Second         // one `nvidia-smi --query-gpu`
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
		SMI: func(ctx context.Context) ([]gpu.NvidiaCard, error) {
			ctx, cancel := context.WithTimeout(ctx, nvidiaSMITimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=index,uuid,name", "--format=csv,noheader")
			// a child that keeps stdout/stderr open must not keep the probe past its kill
			cmd.WaitDelay = time.Second
			out, err := cmd.Output()
			if ctx.Err() != nil {
				return nil, ctx.Err() // killed by the timeout, not a failing driver
			}
			if err != nil {
				return nil, err
			}
			return gpu.ParseSMICards(out), nil
		},
		Docker: func(ctx context.Context) (runtimes, devices []string, err error) {
			cli, err := engine.Docker.Client()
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

// nvidiaRun is what one probe run answers; the cache serves, keeps and drops it whole.
type nvidiaRun struct {
	state   string
	cdi     bool // its run saw gpu.NvidiaCDIAll
	cards   []gpu.NvidiaCard
	devices []string // Docker's discovered device IDs
}

var nvidiaCache struct {
	sync.Mutex
	nvidiaRun // a kept ready keeps its run's
	at        time.Time
	ttl       time.Duration // how long state is kept
	kept      bool          // state is a ready kept over a run that could not answer, not an answer
	own       string        // with kept: that run's own answer
	set       bool
	flight    *nvidiaFlight
	// running is set while a probe goroutine is alive, abandoned or not; only that goroutine clears it
	running bool
}

// cachedNvidiaState is cachedNvidia's state alone.
func cachedNvidiaState(ctx context.Context, h gpu.Host, p gpu.Probes, now func() time.Time) string {
	state, _ := cachedNvidia(ctx, h, p, now)
	return state
}

// cachedNvidia is cachedNvidiaRun's state and CDI flag.
func cachedNvidia(ctx context.Context, h gpu.Host, p gpu.Probes, now func() time.Time) (string, bool) {
	run := cachedNvidiaRun(ctx, h, p, now)
	return run.state, run.cdi
}

// cachedNvidiaRun keeps gpu.NvidiaState's answer, and what the same run saw of cards and devices, for
// 5 s (60 s when nvidia-smi only stopped at its timeout), so a burst of starts runs the probes once:
// callers that arrive while a probe runs wait for it. The probe runs in its own goroutine under
// one overall deadline; at the deadline the answer is deadlineAnswer's, and is cached
// like any other, while the abandoned probe's late result is dropped. The mutex is never held across
// a probe.
func cachedNvidiaRun(ctx context.Context, h gpu.Host, p gpu.Probes, now func() time.Time) nvidiaRun {
	c := &nvidiaCache
	c.Lock()
	if c.set && now().Sub(c.at) < c.ttl {
		defer c.Unlock()
		return c.nvidiaRun
	}
	f := c.flight
	if f == nil && c.running {
		// an abandoned probe is still stuck: start nothing, repeat the timeout answer; a ready kept
		// at its deadline has had its one period, so the deadline's own answer takes over
		if c.kept {
			c.nvidiaRun, c.kept = nvidiaRun{state: c.own}, false // own is never ready
		}
		c.at = now()
		defer c.Unlock()
		return c.nvidiaRun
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
		resolve := func(run nvidiaRun, answered, byProbe bool, ttl time.Duration) (applied, kept bool) {
			c.Lock()
			if byProbe {
				c.running = false
			}
			if c.flight != f { // the deadline or the probe got here first
				c.Unlock()
				return false, false
			}
			kept = !answered && c.set && c.state == gpu.NvidiaReady && !c.kept && run.state != gpu.NvidiaReady
			c.own = run.state
			if kept {
				run = c.nvidiaRun
			}
			c.nvidiaRun, c.at, c.ttl, c.kept, c.set, c.flight = run, now(), ttl, kept, true, nil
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
		var seen nvidiaRun // written and read by the probe goroutine only
		probes.SMI = func(ctx context.Context) ([]gpu.NvidiaCard, error) {
			cards, err := p.SMI(ctx)
			seen.cards = cards
			if err == nil {
				smi.Store(smiAnswered)
			}
			smiTimedOut.Store(errors.Is(err, context.DeadlineExceeded))
			return cards, err
		}
		var dockerFailed atomic.Bool
		probes.Docker = func(ctx context.Context) ([]string, []string, error) {
			runtimes, devices, err := p.Docker(ctx)
			dockerFailed.Store(err != nil)
			if err == nil {
				seen.cdi, seen.devices = gpu.HasCDIAll(devices), devices
			}
			return runtimes, devices, err
		}
		// the probe runs under the first caller's ctx (only context.Background is passed today)
		deadline := nvidiaProbeDeadline // read once: the log below runs after the waiters are gone
		pctx, cancel := context.WithTimeout(ctx, deadline)
		timer := time.AfterFunc(deadline, func() {
			cancel()
			// nothing here may block: only what the probe goroutine already recorded
			resolve(nvidiaRun{state: deadlineAnswer(h, smi.Load())}, false, false, nvidiaStateTTL)
			// once per probe run, after the waiters are released: the cached answer is reused silently
			logger.Warn("the NVIDIA probe did not answer within the deadline; AppManagement must be restarted if it stays stuck", zap.Duration("deadline", deadline))
		})
		go func() {
			seen.state = gpu.NvidiaState(pctx, h, probes)
			timer.Stop()
			cancel()
			// an nvidia-smi timeout is no answer either: a previous ready is kept, for a minute like no_driver
			hung := smiTimedOut.Load()
			ttl := nvidiaStateTTL
			if hung {
				ttl = nvidiaSMIHungTTL
			}
			if applied, kept := resolve(seen, !dockerFailed.Load() && !hung, true, ttl); applied && !kept && hung {
				logger.Warn("nvidia-smi did not answer within its timeout: apps start without the NVIDIA card meanwhile, asked again in a minute", zap.Duration("timeout", nvidiaSMITimeout))
			}
		}()
	}
	c.Unlock()

	<-f.done // closed by whichever of the probe and the deadline comes first
	c.Lock()
	defer c.Unlock()
	return c.nvidiaRun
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
