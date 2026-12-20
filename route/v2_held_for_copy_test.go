package route

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"gotest.tools/v3/assert"
)

// A start or a restart would put the app back up under its copy. A stop is let through, and so
// is everything once the copy is over.
func TestAnAppHeldForACopyIsNotStarted(t *testing.T) {
	r := newReadsRig(t)
	app := "/v2/app_management/compose/" + hiddenApp + "/status"
	one := "/v2/app_management/compose/" + hiddenApp + "/containers/c-hidden/status"

	put := func(path, action string) (int, string) {
		rig := &roleRig{t: t, v2: r.v2}
		got := rig.do(r.v2, http.MethodPut, path, r.admin, `"`+action+`"`)

		return got.Code, got.Body.String()
	}

	for _, kind := range []string{"backup", "restore", "linked-backup"} {
		end, err := service.Begin(hiddenApp, kind)
		assert.NilError(t, err)
		for _, path := range []string{app, one} {
			for _, action := range []string{"start", "restart"} {
				code, body := put(path, action)
				assert.Equal(t, code, http.StatusConflict, "%s %s %s: %s", kind, path, action, body)
				assert.Assert(t, strings.Contains(body, "is busy"), body)
			}
		}
		end()
	}

	end, err := service.Begin(hiddenApp, "update")
	assert.NilError(t, err)
	code, body := put(one, "start")
	assert.Assert(t, code != http.StatusConflict, "an update was never in the way: %s", body)
	end()
	code, body = put(one, "start")
	assert.Assert(t, code != http.StatusConflict, "and nothing is once the copy is over: %s", body)
}
