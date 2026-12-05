package service

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"os/exec"
	"path/filepath"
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
	if ctx.Err() != nil {
		return "no answer in time", false
	}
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
// ours, and its key, its unit and its folder are not ours to replace or change. skip is why it was
// left alone, "" when the state is in place, put back or already there byte for byte (an earlier
// pass, possibly one whose unit did not start). The backup's file is fetched into a folder of its
// own beside the target, for root only whatever the mode of the folder around it, compared with
// what is there, and linked in place when nothing is: the copy never stays.
func putTailscaleState(ctx context.Context, restorer BackupRestorer, units unitControl, destination, remote string) (skip string, err error) {
	const (
		running    = "Tailscale already runs on this machine: left as it is"
		setToStart = "Tailscale is set to start on this machine: left as it is"
		ownKey     = "this machine has a Tailscale state of its own: left as it is"
	)

	// before anything is read: a machine left alone is left alone whatever its files say
	if units.Active(tailscaleUnit) {
		return running, nil
	}
	own, err := os.ReadFile(tailscaleStatePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	exists := err == nil
	// an enabled unit with a state is the earlier pass of this restore, or a Tailscale that is
	// not ours: the bytes tell
	if units.Enabled(tailscaleUnit) && !exists {
		return setToStart, nil
	}

	// the folder is the owner's when it is there, and is only made when it is not
	dir := filepath.Dir(tailscaleStatePath)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	scratch, err := os.MkdirTemp(dir, ".restored-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(scratch)
	fetched := filepath.Join(scratch, filepath.Base(tailscaleStatePath))
	if err := restorer.RestoreFile(ctx, destination, remote, fetched); err != nil {
		return "", err
	}
	// the key travels with the copy, maybe with a default mode: tightened before anything else
	if err := tightenRestored(fetched); err != nil {
		return "", fmt.Errorf("it came back, and could not be made readable by root only: %w", err)
	}

	theirs, err := os.ReadFile(fetched)
	if err != nil {
		return "", err
	}
	same := false
	if exists {
		// the backup only holds the state of a box on a relay's network: the same bytes are this
		// box's own place there, put back by an earlier pass
		if same = bytes.Equal(own, theirs); !same {
			if units.Enabled(tailscaleUnit) {
				return setToStart, nil
			}

			return ownKey, nil
		}
	}

	if !same && !stdjson.Valid(theirs) {
		return "the backup's Tailscale state cannot be read: left out", nil
	}

	// asked again right before the write: the fetch took a while
	if units.Active(tailscaleUnit) {
		return running, nil
	}
	if units.Enabled(tailscaleUnit) && !same {
		return setToStart, nil
	}
	if !same {
		// fails if a state appeared meanwhile
		if err := os.Link(fetched, tailscaleStatePath); errors.Is(err, iofs.ErrExist) {
			return ownKey, nil
		} else if err != nil {
			return "", err
		}
	}

	return "", nil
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

	// the wait bounds the status command too: one that hangs must not hold the box's services down
	ctx, cancel := context.WithTimeout(ctx, tailscaleWait)
	defer cancel()
	for {
		state, online := tailscaleOnline(ctx)
		if online {
			return nil
		}
		// NeedsLogin: the relay no longer knows this node, waiting cannot help
		if state != "NeedsLogin" && ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-time.After(tailscalePoll):
				continue
			}
		}
		logger.Error("this box is not on the relay's private network after its state was put back", zap.String("state", state))

		return []string{came + "the box is not on it: " + state}
	}
}
