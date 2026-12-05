package service

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

const tailscaleUnit = "tailscaled"

// how long the box is given to show up on the private network, and how often it is asked;
// variables so a test waits for milliseconds
var (
	tailscaleWait = 30 * time.Second
	tailscalePoll = 2 * time.Second
)

// tailscaleOnline is what `tailscale status` says: the state of the backend, and whether
// this node is on the network. A seam so a test runs no command.
var tailscaleOnline = func(ctx context.Context) (state string, online bool) {
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	if err != nil {
		return err.Error(), false
	}
	var status struct {
		BackendState string
		Self         struct{ Online bool }
	}
	if err := stdjson.Unmarshal(out, &status); err != nil {
		return err.Error(), false
	}

	return status.BackendState, status.BackendState == "Running" && status.Self.Online
}

// putTailscaleState puts the node key of the backup back where Tailscale keeps it, only on a
// machine that has none of its own: the owner may use Tailscale here for a network that is not
// ours, and its key, or its unit, are not ours to replace. skip is why it was left alone, "" when
// it came back. The backup's file is fetched beside the target, compared with what is there, and
// renamed over it or removed: the copy never stays.
func putTailscaleState(ctx context.Context, restorer BackupRestorer, units unitControl, destination, remote string) (skip string, err error) {
	if units.Active(tailscaleUnit) || units.Enabled(tailscaleUnit) {
		return "Tailscale already runs on this machine: left as it is", nil
	}

	fetched := tailscaleStatePath + ".restored"
	defer os.Remove(fetched)
	if err := restorer.RestoreFile(ctx, destination, remote, fetched); err != nil {
		return "", err
	}
	// the key travels with the copy, maybe with a default mode: tightened before anything else
	if err := tightenRestored(fetched); err != nil {
		return "", fmt.Errorf("it came back, and could not be made readable by root only: %w", err)
	}

	own, err := os.ReadFile(tailscaleStatePath)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return "", err
	default:
		theirs, err := os.ReadFile(fetched)
		if err != nil {
			return "", err
		}
		if !bytes.Equal(own, theirs) {
			return "this machine has a Tailscale state of its own: left as it is", nil
		}
	}

	return "", os.Rename(fetched, tailscaleStatePath)
}

// startTailscale enables and starts the unit on the state that came back, then waits for the
// node. Neither a unit that does not start nor a node that does not show up fails the restore:
// each is a note for the owner.
func startTailscale(ctx context.Context, units unitControl) []string {
	const came = "the place of this box on the relay's private network came back, but "

	err := units.Enable(tailscaleUnit)
	if err == nil {
		err = units.Start(tailscaleUnit)
	}
	if err != nil {
		logger.Error("tailscaled did not start after its state was put back", zap.Error(err))

		return []string{came + "Tailscale did not start: " + err.Error()}
	}

	deadline := time.Now().Add(tailscaleWait)
	for {
		state, online := tailscaleOnline(ctx)
		if online {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			logger.Error("this box is not on the relay's private network after its state was put back", zap.String("state", state))

			return []string{came + "the box is not on it: " + state}
		}
		select {
		case <-ctx.Done():
		case <-time.After(tailscalePoll):
		}
	}
}
