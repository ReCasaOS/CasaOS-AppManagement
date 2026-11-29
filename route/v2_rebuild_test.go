package route

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"gotest.tools/v3/assert"
)

// A rebuild names apps and folders of the whole box: it is the administrator's to see as
// well as to run, unlike most reads.
func TestARebuildIsTheAdministratorsToSeeAndToRun(t *testing.T) {
	r := newRoleRig(t)
	was := service.RebuildPath
	service.RebuildPath = filepath.Join(t.TempDir(), "rebuild.json")
	t.Cleanup(func() { service.RebuildPath = was })

	const base = "/v2/app_management/backup/rebuild"
	for _, call := range [][3]string{
		{http.MethodGet, base, ""},
		{http.MethodGet, base + "/check?destination=nas", ""},
		{http.MethodPost, base, `{"destination":"nas","box_stamp":"s","apps":[]}`},
		{http.MethodPost, base + "/resume", ""},
		{http.MethodPost, base + "/abort", ""},
		{http.MethodDelete, base, ""},
	} {
		got := r.do(r.v2, call[0], call[1], r.user, call[2])
		assert.Equal(t, got.Code, http.StatusForbidden, "%s %s: %s", call[0], call[1], got.Body.String())
	}

	assert.Equal(t, r.do(r.v2, http.MethodGet, base, r.admin, "").Code, http.StatusNoContent)
	for _, path := range []string{base + "/resume", base + "/abort"} {
		assert.Equal(t, r.do(r.v2, http.MethodPost, path, r.admin, "").Code, http.StatusBadRequest, path)
	}
	assert.Equal(t, r.do(r.v2, http.MethodDelete, base, r.admin, "").Code, http.StatusBadRequest)

	// one under way: shown, and a second one refused before anything is read
	assert.NilError(t, os.WriteFile(service.RebuildPath, []byte(`{"destination":"nas","phase":"apps","apps":[]}`), 0o600))
	got := r.do(r.v2, http.MethodGet, base, r.admin, "")
	assert.Equal(t, got.Code, http.StatusOK, got.Body.String())
	assert.Assert(t, strings.Contains(got.Body.String(), `"phase":"apps"`), got.Body.String())
	second := r.do(r.v2, http.MethodPost, base, r.admin, `{"destination":"nas","box_stamp":"s","apps":[]}`)
	assert.Equal(t, second.Code, http.StatusBadRequest, second.Body.String())
	assert.Assert(t, strings.Contains(second.Body.String(), service.ErrRebuildOpen.Error()), second.Body.String())

	// one nobody can read is said, never "none"
	assert.NilError(t, os.WriteFile(service.RebuildPath, []byte(`{`), 0o600))
	assert.Equal(t, r.do(r.v2, http.MethodGet, base, r.admin, "").Code, http.StatusInternalServerError)
}
