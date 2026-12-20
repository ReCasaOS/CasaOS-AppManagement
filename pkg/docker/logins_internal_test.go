package docker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	cliconfig "github.com/docker/cli/cli/config"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/docker/cli/cli/config/types"
)

// loginHome points Docker's config at an empty folder and has the registry take every login but a password of "wrong".
func loginHome(t *testing.T) string {
	t.Helper()
	t.Setenv("DOCKER_CONFIG", "")
	home := filepath.Join(t.TempDir(), ".docker")
	previous := cliconfig.Dir()
	cliconfig.SetDir(home)
	check := checkLogin
	checkLogin = func(_ context.Context, server, _, password string) error {
		if password == "wrong" {
			return errors.New("Get \"https://" + server + "/v2/\": unauthorized")
		}
		return nil
	}
	t.Cleanup(func() { cliconfig.SetDir(previous); checkLogin = check })
	return home
}

func TestTheNameALoginIsFiledUnder(t *testing.T) {
	for typed, want := range map[string]string{
		"ghcr.io":                          "ghcr.io",
		" HTTPS://GHCR.io/ ":               "ghcr.io",
		"registry.example.org:5000/team/x": "registry.example.org:5000",
		"http://192.168.1.20:5000":         "192.168.1.20:5000",
		"":                                 HubServer,
		"docker.io":                        HubServer,
		"index.docker.io":                  HubServer,
		HubServer:                          HubServer,
	} {
		if got, err := LoginServer(typed); err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", typed, got, err, want)
		}
	}
	for _, typed := range []string{"ghcr io", "user@ghcr.io", "ghcr.io:port", "-x.org", "a\nb"} {
		if _, err := LoginServer(typed); !errors.Is(err, ErrLoginInvalid) {
			t.Errorf("%q: %v", typed, err)
		}
	}
}

func TestALoginIsCheckedFiledListedAndForgotten(t *testing.T) {
	home := loginHome(t)
	if logins, err := Logins(); err != nil || len(logins) != 0 {
		t.Fatalf("%v %v", logins, err)
	}

	// a login the registry refuses writes nothing, and says why without the password
	_, err := SaveLogin(context.Background(), "ghcr.io", "octocat", "wrong")
	if !errors.Is(err, ErrLoginInvalid) || !strings.Contains(err.Error(), "unauthorized") || strings.Contains(err.Error(), "wrong") {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "config.json")); !os.IsNotExist(err) {
		t.Fatal("a refused login was written")
	}

	if login, err := SaveLogin(context.Background(), "https://ghcr.io/", " octocat ", "t0ken"); err != nil || login != (Login{"ghcr.io", "octocat"}) {
		t.Fatalf("%v %v", login, err)
	}
	if _, err := SaveLogin(context.Background(), "docker.io", "acme", "s3cret"); err != nil {
		t.Fatal(err)
	}
	// a second login for a registry replaces the first
	if _, err := SaveLogin(context.Background(), "ghcr.io", "hubot", "t0ken2"); err != nil {
		t.Fatal(err)
	}
	logins, err := Logins()
	if err != nil || len(logins) != 2 || logins[0] != (Login{"ghcr.io", "hubot"}) || logins[1] != (Login{HubServer, "acme"}) {
		t.Fatalf("%v %v", logins, err)
	}

	// the file is the one docker login writes, to its owner only, and a pull finds the login in it
	info, err := os.Stat(filepath.Join(home, "config.json"))
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("%v %v", info, err)
	}
	for image, user := range map[string]string{"ghcr.io/hubot/app:1": "hubot", "acme/app": "acme"} {
		auth, err := EncodedConfigAuth(image)
		if err != nil || auth == "" {
			t.Fatalf("%s: %q %v", image, auth, err)
		}
		if got := decodeLogin(t, auth); got["username"] != user {
			t.Fatalf("%s: %v", image, got)
		}
	}

	if err := DeleteLogin("ghcr.io"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteLogin("ghcr.io"); !errors.Is(err, ErrNoLogin) {
		t.Fatal(err)
	}
	if logins, _ := Logins(); len(logins) != 1 || logins[0].Server != HubServer {
		t.Fatalf("%v", logins)
	}
}

func decodeLogin(t *testing.T, encoded string) map[string]string {
	t.Helper()
	raw, err := base64.URLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestALoginWithoutANameOrAPasswordIsRefusedBeforeTheRegistryIsAsked(t *testing.T) {
	loginHome(t)
	asked := false
	checkLogin = func(context.Context, string, string, string) error { asked = true; return nil }
	for _, c := range [][3]string{{"ghcr.io", "", "p"}, {"ghcr.io", "a:b", "p"}, {"ghcr.io", "a", ""}, {"ghcr.io", "a", "p\nq"}, {"not a host", "a", "p"}} {
		if _, err := SaveLogin(context.Background(), c[0], c[1], c[2]); !errors.Is(err, ErrLoginInvalid) {
			t.Errorf("%v: %v", c, err)
		}
	}
	if asked {
		t.Fatal("the registry was asked")
	}
}

func TestAConfigThatKeepsItsLoginsInAHelperIsLeftAlone(t *testing.T) {
	home := loginHome(t)
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	text := `{"credsStore":"pass","auths":{"ghcr.io":{}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	// the list is empty, and a change says why
	if logins, err := Logins(); err != nil || len(logins) != 0 {
		t.Fatalf("%v %v", logins, err)
	}
	if _, err := SaveLogin(context.Background(), "ghcr.io", "a", "p"); !errors.Is(err, ErrLoginHelper) {
		t.Fatal(err)
	}
	if err := DeleteLogin("ghcr.io"); !errors.Is(err, ErrLoginHelper) {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(home, "config.json")); string(got) != text {
		t.Fatalf("%s", got)
	}
}

// The update check and the tag listing sign in by themselves, with the login a pull would send: whatever the password holds.
func TestTheUpdateCheckSignsInWithTheLoginAsTyped(t *testing.T) {
	for _, password := range []string{"s3cret", "p?", "pp?", "ppp?", "~~~", "é", "a:b", "p>q"} {
		encoded, err := EncodeAuth(types.AuthConfig{Username: "ci", Password: password})
		if err != nil {
			t.Fatal(err)
		}
		want := base64.StdEncoding.EncodeToString([]byte("ci:" + password))
		if got := TransformAuth(encoded); got != want {
			t.Errorf("%q: %q, want %q", password, got, want)
		}
	}
}

// A real registry, when one is named: LOGIN_REGISTRY=host:port LOGIN_USER=… LOGIN_PASSWORD=…, on the Docker this test reaches.
func TestALoginIsTakenByARealRegistryAndServesAPull(t *testing.T) {
	server, user, password := os.Getenv("LOGIN_REGISTRY"), os.Getenv("LOGIN_USER"), os.Getenv("LOGIN_PASSWORD")
	if server == "" {
		t.Skip("LOGIN_REGISTRY is not set")
	}
	t.Setenv("DOCKER_CONFIG", "")
	previous := cliconfig.Dir()
	cliconfig.SetDir(filepath.Join(t.TempDir(), ".docker"))
	t.Cleanup(func() { cliconfig.SetDir(previous) })
	image := server + "/nothing/here:latest"
	pull := func() string {
		err := PullImage(context.Background(), engine.Docker, image, func(out io.ReadCloser) { _, _ = io.Copy(io.Discard, out) })
		if err == nil {
			t.Fatal("an image that is not there was pulled")
		}
		return err.Error()
	}

	before := pull()
	if _, err := SaveLogin(context.Background(), server, user, password+"x"); !errors.Is(err, ErrLoginInvalid) {
		t.Fatalf("a wrong password: %v", err)
	}
	if logins, _ := Logins(); len(logins) != 0 {
		t.Fatalf("a refused login was kept: %v", logins)
	}
	login, err := SaveLogin(context.Background(), server, user, password)
	if err != nil || login != (Login{server, user}) {
		t.Fatalf("%v %v", login, err)
	}
	after := pull()
	t.Logf("without the login: %s", before)
	t.Logf("with the login: %s", after)
	if before == after {
		t.Fatal("the login changed nothing to the pull")
	}
}
