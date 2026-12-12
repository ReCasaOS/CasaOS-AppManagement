package docker

import (
	"context"
	"testing"
	"time"
)

// A pull waits while pulls are held, and goes once they are let go.
func TestAHeldPullWaits(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://127.0.0.1:1") // no daemon: the pull fails at once when it runs
	release := HoldPulls()
	done := make(chan struct{})
	go func() {
		_ = PullImage(context.Background(), "app:1", nil)
		close(done)
	}()

	select {
	case <-done:
		release()
		t.Fatal("a pull ran while pulls were held")
	case <-time.After(200 * time.Millisecond):
	}
	release()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a pull still waits once let go")
	}
}
