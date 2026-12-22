package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
)

func composeFor(t *testing.T, yaml string) *ComposeApp {
	t.Helper()
	app, err := NewComposeAppFromYAML([]byte(yaml), true, false)
	if err != nil {
		t.Fatal(err)
	}

	return app
}

func TestThePlanSaysWhatMovesAndWhy(t *testing.T) {
	logger.LogInitConsoleOnly()

	installed := map[string]*ComposeApp{
		"alpha": composeFor(t, "name: alpha\nservices:\n  web:\n    image: nginx:1.25\n  db:\n    image: postgres:16\nx-casaos:\n  main: web\n  store_app_id: alpha\n  title:\n    en_us: Alpha\n  icon: https://icons/alpha.png\n"),
		"beta":  composeFor(t, "name: beta\nservices:\n  app:\n    image: ghcr.io/x/beta:latest\n"),
		"gamma": composeFor(t, "name: gamma\nservices:\n  app:\n    image: gamma:2\nx-casaos:\n  main: app\n  store_app_id: gamma\n"),
	}
	catalogue := map[string]*ComposeApp{
		"alpha": composeFor(t, "name: alpha\nservices:\n  web:\n    image: nginx:1.27\n  db:\n    image: postgres:16\nx-casaos:\n  main: web\n  store_app_id: alpha\n"),
	}
	available := func(app *ComposeApp) bool { return app.Name != "gamma" }
	storeCompose := func(id string) (*ComposeApp, error) {
		if app, ok := catalogue[id]; ok {
			return app, nil
		}

		return nil, errors.New("not in the catalogue")
	}

	plan := PlanUpdateAll(context.Background(), installed, available, storeCompose, true)
	if len(plan) != 2 {
		t.Fatalf("two apps have an update on offer, got %+v", plan)
	}

	alpha := plan[0]
	if alpha.Id != "alpha" || alpha.Title != "Alpha" || alpha.Icon != "https://icons/alpha.png" || alpha.Kind != codegen.Catalogue {
		t.Fatalf("alpha: %+v", alpha)
	}
	if len(alpha.Services) != 1 || alpha.Services[0].Name != "web" || alpha.Services[0].From != "nginx:1.25" || alpha.Services[0].To != "nginx:1.27" {
		t.Fatalf("only the image the catalogue moves is listed: %+v", alpha.Services)
	}

	beta := plan[1]
	if beta.Id != "beta" || beta.Title != "beta" || beta.Kind != codegen.Image {
		t.Fatalf("an app with no catalogue entry is a re-pull, named by its name: %+v", beta)
	}
	if len(beta.Services) != 1 || beta.Services[0].From != "ghcr.io/x/beta:latest" || beta.Services[0].To != "ghcr.io/x/beta:latest" {
		t.Fatalf("every service, as it is: %+v", beta.Services)
	}
}

func TestTheRunGoesOneAppAtATimeAndOnlyOneRunAtATime(t *testing.T) {
	updateAll.run = nil
	t.Cleanup(func() { updateAll.run = nil })

	order := []string{}
	release := make(chan struct{})
	update := func(_ context.Context, id string, _ bool) (codegen.ComposeAppUpdateRunAppState, string, []BlockedImage) {
		order = append(order, id)
		<-release
		if id == "two" {
			return codegen.ComposeAppUpdateRunAppStateFailed, "the registry said no", nil
		}

		return codegen.ComposeAppUpdateRunAppStateUpdated, "", nil
	}

	run, err := StartUpdateAll([]string{"one", "two", "three"}, nil, update)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Apps) != 3 || run.Apps[0].State != codegen.ComposeAppUpdateRunAppStateQueued && run.Apps[0].State != codegen.ComposeAppUpdateRunAppStateUpdating {
		t.Fatalf("the run starts with the list, queued: %+v", run.Apps)
	}

	if _, err := StartUpdateAll([]string{"four"}, nil, update); !errors.Is(err, ErrUpdateAllRunning) {
		t.Fatalf("a second run while one is going is refused, got %v", err)
	}

	for range 3 {
		release <- struct{}{}
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		current := CurrentUpdateAllRun()
		if current.FinishedAt != nil {
			run = current
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the run never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if len(order) != 3 || order[0] != "one" || order[1] != "two" || order[2] != "three" {
		t.Fatalf("in the order given, one after another: %v", order)
	}
	if run.Apps[0].State != codegen.ComposeAppUpdateRunAppStateUpdated || run.Apps[2].State != codegen.ComposeAppUpdateRunAppStateUpdated {
		t.Fatalf("what became of each: %+v", run.Apps)
	}
	if run.Apps[1].State != codegen.ComposeAppUpdateRunAppStateFailed || run.Apps[1].Message == nil || *run.Apps[1].Message != "the registry said no" {
		t.Fatalf("a failure keeps its reason and the run goes on: %+v", run.Apps[1])
	}

	if _, err := StartUpdateAll([]string{"four"}, nil, update); err != nil {
		t.Fatalf("a finished run makes way for the next: %v", err)
	}
	release <- struct{}{}
}

// The plan of a re-pull lists the services the last check found moved, not every service of
// the app; with no such answer it lists what a pull fetches, never a service built here.
func TestThePlanListsOnlyTheServicesWhoseImageMoved(t *testing.T) {
	logger.LogInitConsoleOnly()

	installed := map[string]*ComposeApp{
		"jarvis": composeFor(t, "name: jarvis\nservices:\n  honcho:\n    image: ghcr.io/acme/honcho:latest\n  redis:\n    image: redis:8.2\n  hermes:\n    image: jarvis-hermes:latest\n    build: ./hermes\n"),
	}
	available := func(*ComposeApp) bool { return true }
	noStore := func(string) (*ComposeApp, error) { return nil, errors.New("not in the catalogue") }
	names := func(plan []codegen.ComposeAppUpdatePlanApp) []string {
		out := []string{}
		for _, service := range plan[0].Services {
			out = append(out, service.Name)
		}
		return out
	}

	imageUpdates.Lock()
	imageUpdates.moved = map[string][]string{}
	imageUpdates.Unlock()
	t.Cleanup(func() {
		imageUpdates.Lock()
		imageUpdates.moved = map[string][]string{}
		imageUpdates.Unlock()
	})

	got := names(PlanUpdateAll(context.Background(), installed, available, noStore, false))
	if len(got) != 2 || got[0] != "honcho" || got[1] != "redis" {
		t.Fatalf("no answer kept: what a pull fetches, without the built service, got %v", got)
	}

	imageUpdates.Lock()
	imageUpdates.moved["jarvis"] = []string{"honcho"}
	imageUpdates.Unlock()

	got = names(PlanUpdateAll(context.Background(), installed, available, noStore, false))
	if len(got) != 1 || got[0] != "honcho" {
		t.Fatalf("only the service whose image moved, got %v", got)
	}

	// a service renamed since the check: the kept name matches nothing, so the fallback
	imageUpdates.Lock()
	imageUpdates.moved["jarvis"] = []string{"honcho-old"}
	imageUpdates.Unlock()

	got = names(PlanUpdateAll(context.Background(), installed, available, noStore, false))
	if len(got) != 2 || got[0] != "honcho" || got[1] != "redis" {
		t.Fatalf("a kept name the app no longer has: what a pull fetches, got %v", got)
	}
}
