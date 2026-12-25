package route

import (
	"encoding/json"
	"net/http"
	"testing"

	"gotest.tools/v3/assert"
)

// The services of the cluster are the owner's: a `user` account is refused before the engine is
// asked. The owner's read goes through the spec and its validator to the handler, which answers
// for the box's engine; writes are not sent as the owner here, so that no test acts on the
// cluster of a machine that happens to manage one.
func TestTheSwarmRoutesAreServedToTheOwnerOnly(t *testing.T) {
	r := newReadsRig(t)

	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/swarm/services", ""},
		{http.MethodPost, "/swarm/services", `{"name":"web","image":"nginx"}`},
		{http.MethodPut, "/swarm/services/web", `{"replicas":2}`},
		{http.MethodDelete, "/swarm/services/web", ""},
		{http.MethodPost, "/swarm/services/web/rollback", ""},
		{http.MethodPost, "/swarm/services/web/rebalance", ""},
		{http.MethodGet, "/swarm/services/web/logs?tail=10", ""},
		{http.MethodPost, "/swarm/stacks", `{"name":"blog","file":"services: {}"}`},
		{http.MethodDelete, "/swarm/stacks/blog", ""},
	} {
		got := r.do(r.v2, c.method, "/v2/app_management"+c.path, r.user, c.body)
		assert.Equal(t, got.Code, http.StatusForbidden, "%s %s: %s", c.method, c.path, bodyOf(got))
	}

	// a field the spec does not name is the validator's refusal, before any handler
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPost, "/swarm/services", `{"name":"web","image":"nginx","replica":2}`},
		{http.MethodPut, "/swarm/services/web", `{"replica":2}`},
		{http.MethodPut, "/swarm/services/web", `{"health":{"test":"true","every":5}}`},
		{http.MethodPut, "/swarm/services/web", `{"update_order":"sideways"}`},
		{http.MethodGet, "/swarm/services/web/logs?tail=5000", ""},
		{http.MethodPost, "/swarm/stacks", `{"name":"blog","stack":"services: {}"}`},
	} {
		got := r.do(r.v2, c.method, "/v2/app_management"+c.path, r.admin, c.body)
		assert.Equal(t, got.Code, http.StatusBadRequest, "%s %s: %s", c.method, c.path, bodyOf(got))
	}

	got := r.do(r.v2, http.MethodGet, "/v2/app_management/swarm/services", r.admin, "")
	var answer struct {
		Data struct {
			Reason   string `json:"reason"`
			Services []any  `json:"services"`
		} `json:"data"`
	}
	assert.NilError(t, json.Unmarshal(got.Body.Bytes(), &answer), bodyOf(got))
	// 200 on a manager, else the handler's own refusal: never the validator's or the router's
	assert.Assert(t, got.Code == http.StatusOK && answer.Data.Services != nil || answer.Data.Reason != "", "%d %s", got.Code, bodyOf(got))
}
