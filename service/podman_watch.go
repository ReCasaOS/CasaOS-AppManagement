package service

import (
	"context"
	"os/exec"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/docker/api/types/events"
	"go.uber.org/zap"
)

// What Podman's events say otherwise than Docker's: a stop a person asked for sends no kill, a
// health check says it ran and not what it found, and `restart` comes before the die of a restart
// asked for, after the die of one the policy makes.

// podmanAsk is what the events leave out, asked of Podman.
type podmanAsk struct {
	health  func() string // of the container now
	stopped func() bool   // by a person
}

// podmanActions is the actions Docker would have sent for one of Podman's.
func (w *dockerWatch) podmanActions(name, action, exitCode string, ask podmanAsk) []string {
	c := w.containers[name]
	switch action {
	case "restart":
		// one the watch forgot has run quietly for long
		if c == nil || c.running {
			return []string{"kill"}
		}

		return nil
	case "die":
		if exitCode != "0" && ask.stopped() {
			return []string{"kill", "die"}
		}
	case "health_status":
		// said at every check: only a change is an event
		switch health := ask.health(); {
		case health == "unhealthy" && (c == nil || !c.unhealthy):
			return []string{"health_status: unhealthy"}
		case health == "healthy" && (c == nil || !c.running || c.unhealthy):
			return []string{"health_status: healthy"}
		}

		return nil
	}

	return []string{action}
}

// podmanMessages is podmanActions on a whole event, as the watch and the logs read it.
func (w *dockerWatch) podmanMessages(ctx context.Context, m events.Message, ofAnApp bool) []events.Message {
	id := m.Actor.ID
	action := string(m.Action)
	if action == "health_status" && !ofAnApp {
		return nil // nothing remembers what it was
	}
	stopped := func() bool {
		yes, err := engine.Podman.StoppedByPerson(ctx, id)
		if err != nil {
			logger.Error("Podman does not say whether a container was stopped by somebody", zap.Error(err), zap.String("container", id))
		}

		return yes
	}
	switch action {
	case "die":
		// kept whatever the exit code, for the next boot
		byPerson, stopping := stopped(), boxIsStopping()
		if byPerson && !stopping {
			rememberPodmanStopped(id, true)
		}
		stopped = func() bool { return byPerson || stopping }
	case "start":
		rememberPodmanStopped(id, false)
	}

	var out []events.Message
	for _, a := range w.podmanActions(m.Actor.Attributes["name"], action, m.Actor.Attributes["exitCode"], podmanAsk{
		health:  func() string { return engine.Podman.Health(ctx, id) },
		stopped: stopped,
	}) {
		m.Action = events.Action(a)
		out = append(out, m)
	}

	return out
}

func rememberPodmanStopped(id string, stopped bool) {
	if podmanStopped.Has(id) == stopped {
		return
	}
	if err := podmanStopped.Set(id, stopped); err != nil {
		logger.Error("a container stopped on Podman cannot be written down", zap.Error(err), zap.String("container", id))
	}
}

// boxIsStopping says the box is going down: systemd then kills Podman's containers one by one,
// which is no crash.
var boxIsStopping = func() bool {
	out, _ := exec.Command("systemctl", "is-system-running").Output() // exits 1 for every answer but `running`

	return strings.TrimSpace(string(out)) == "stopping"
}
