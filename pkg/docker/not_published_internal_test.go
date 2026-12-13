package docker

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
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
	t.Setenv("REPO_USER", "")
	t.Setenv("DOCKER_CONFIG", t.TempDir()) // no credentials for any registry

	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		err := notPublishedOr(headAnswering(t, code), "main-rollback:2026-11-08")
		assert.Assert(t, errors.Is(err, ErrNotPublished), "status %d: %v", code, err)
	}

	for _, code := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway} {
		err := notPublishedOr(headAnswering(t, code), "main-rollback:2026-11-08")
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
	err = notPublishedOr(err, "acme/main:1.0")
	assert.Assert(t, err != nil && !errors.Is(err, ErrNotPublished), "%v", err)
	var status *RegistryStatusError
	assert.Assert(t, !errors.As(err, &status))
}

// A refusal while the box holds credentials for the registry is a login that stopped working,
// not an image that is nowhere: the image may have moved behind it.
func TestARefusalWithCredentialsIsNoAnswer(t *testing.T) {
	t.Setenv("REPO_USER", "someone")
	t.Setenv("REPO_PASS", "secret")

	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		err := notPublishedOr(headAnswering(t, code), "private.example/main:1.0")
		assert.Assert(t, err != nil && !errors.Is(err, ErrNotPublished), "status %d: %v", code, err)
	}
	// a tag that does not exist is not found whoever asks
	err := notPublishedOr(headAnswering(t, http.StatusNotFound), "private.example/main:1.0")
	assert.Assert(t, errors.Is(err, ErrNotPublished))
}
