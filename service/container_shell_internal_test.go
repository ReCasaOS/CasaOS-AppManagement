package service

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Podman refuses an exec whose environment has an entry without "=", and nano draws for
// the size in COLUMNS and LINES when they are set (#299).
func TestTheContainerShellAsksForAnExecEveryEngineTakes(t *testing.T) {
	var asked struct{ Env, Cmd []string }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.Header().Set("API-Version", "1.41")
		case strings.HasSuffix(r.URL.Path, "/containers/app/exec"):
			_ = json.NewDecoder(r.Body).Decode(&asked)
			http.Error(w, `{"message":"enough"}`, http.StatusConflict)
		}
	}))
	defer server.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())

	if _, _, err := (&dockerService{}).CreateContainerShellSession("app", 24, 80); err == nil {
		t.Fatal("the engine refused, the session did not")
	}

	for _, e := range asked.Env {
		if !strings.Contains(e, "=") {
			t.Errorf("environment entry %q has no =", e)
		}
	}
	if cmd := strings.Join(asked.Cmd, " "); !strings.Contains(cmd, "unset COLUMNS LINES") {
		t.Errorf("command = %q, want COLUMNS and LINES dropped", cmd)
	}
}
