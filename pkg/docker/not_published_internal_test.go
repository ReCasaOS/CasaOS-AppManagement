package docker

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"gotest.tools/v3/assert"
)

// headAnswering is GetDigest asked of a registry that answers every HEAD with code.
func headAnswering(t *testing.T, code int) error {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
	}))
	defer server.Close()

	_, err := GetDigest(server.URL+"/v2/library/main-rollback/manifests/2026-11-08", "Bearer x")
	return err
}

// CasaOS#322: a registry that says it has no such image answered; one that cannot be reached,
// or that answers it cannot say, did not.
func TestARegistryThatHasNoSuchImageAnswered(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		err := notPublishedOr(headAnswering(t, code), true)
		assert.Assert(t, errors.Is(err, ErrNotPublished), "status %d: %v", code, err)
	}

	for _, code := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway} {
		err := notPublishedOr(headAnswering(t, code), true)
		assert.Assert(t, err != nil && !errors.Is(err, ErrNotPublished), "status %d: %v", code, err)
		var status *RegistryStatusError
		assert.Assert(t, errors.As(err, &status))
		assert.Equal(t, status.Code, code)
	}
}

func TestARegistryThatCannotBeReachedSaysNothing(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NilError(t, err)
	addr := listener.Addr().String()
	listener.Close()

	_, err = GetDigest("http://"+addr+"/v2/acme/main/manifests/1.0", "Bearer x")
	err = notPublishedOr(err, true)
	assert.Assert(t, err != nil && !errors.Is(err, ErrNotPublished), "%v", err)
	var status *RegistryStatusError
	assert.Assert(t, !errors.As(err, &status))
}

// A refusal while the box holds credentials for the registry is a login that stopped working,
// not an image that is nowhere: the image may have moved behind it.
func TestARefusalWithCredentialsIsNoAnswer(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		err := notPublishedOr(headAnswering(t, code), false)
		assert.Assert(t, err != nil && !errors.Is(err, ErrNotPublished), "status %d: %v", code, err)
	}
	// a tag that does not exist is not found whoever asks
	err := notPublishedOr(headAnswering(t, http.StatusNotFound), false)
	assert.Assert(t, errors.Is(err, ErrNotPublished))
}

// A token service that cannot answer leaves the manifest refused for want of a token: that
// refusal is no "not published" (CasaOS#322).
func TestATokenServiceThatCannotAnswerIsNoAnswer(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"errors":[{"code":"UNAVAILABLE"}]}`))
		}))
		_, err := GetBearerHeader(fmt.Sprintf(`bearer realm="%s/token",service="registry"`, server.URL), "main-rollback:2026-11-08", "")
		server.Close()
		assert.Assert(t, err != nil, "status %d", code)
	}

	// a token service that refuses still gives way to the manifest's own answer, as before
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":[{"code":"DENIED"}]}`))
	}))
	defer server.Close()
	token, err := GetBearerHeader(fmt.Sprintf(`bearer realm="%s/token",service="registry"`, server.URL), "main-rollback:2026-11-08", "")
	assert.NilError(t, err)
	assert.Equal(t, token, "Bearer ")
}

// A credential helper that cannot run is no "no login": the update check would read the refusal
// that follows as an image the registry lacks. A pull still goes on anonymously, as before.
func TestABrokenCredentialHelperIsNotNoLogin(t *testing.T) {
	dir := t.TempDir()
	assert.NilError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"credsStore":"casaos-322-missing-helper"}`), 0o600))
	t.Setenv("DOCKER_CONFIG", dir)
	t.Setenv("REPO_USER", "")

	auth, err := loginOf("main-rollback:2026-11-08")
	assert.Assert(t, err != nil, "auth %q", auth)

	auth, err = EncodedAuth("main-rollback:2026-11-08")
	assert.NilError(t, err)
	assert.Equal(t, auth, "")

	// a config with no login at all is "none", not a failure
	assert.NilError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{}`), 0o600))
	auth, err = loginOf("main-rollback:2026-11-08")
	assert.NilError(t, err)
	assert.Equal(t, auth, "")
}
