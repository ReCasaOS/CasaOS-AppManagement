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

var nvidiaCache struct {
	sync.Mutex
	state string
	at    time.Time
	set   bool
}

// cachedNvidiaState keeps gpu.NvidiaState's answer for 5 s, so a burst of starts runs the probes once.
func cachedNvidiaState(ctx context.Context, h gpu.Host, p gpu.Probes, now func() time.Time) string {
	nvidiaCache.Lock()
	defer nvidiaCache.Unlock()
	if t := now(); nvidiaCache.set && t.Sub(nvidiaCache.at) < nvidiaStateTTL {
		return nvidiaCache.state
	}
	nvidiaCache.state = gpu.NvidiaState(ctx, h, p)
	nvidiaCache.at, nvidiaCache.set = now(), true
	return nvidiaCache.state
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
