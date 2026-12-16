package v2

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/hostdev"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

func getHostDevices(t *testing.T, owner bool) *httptest.ResponseRecorder {
	t.Helper()
	old := listHostDevices
	t.Cleanup(func() { listHostDevices = old })
	listHostDevices = func() []hostdev.Device {
		return []hostdev.Device{
			{Path: "/dev/dri/renderD128", Kind: "render", Driver: "panthor", GID: 992, Group: "render"},
			{Path: "/dev/dma_heap/system", Kind: "dma_heap", GID: 0, Group: "root"},
			{Path: "/dev/video0", Kind: "video", Driver: "mvx", GID: -1, Name: "linlon-video"},
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	if owner {
		request = internalRequest(t, request)
	} else {
		request.RemoteAddr = "203.0.113.5:40000"
		request.Header.Set("user_id", "2")
	}
	recorder := httptest.NewRecorder()
	assert.NilError(t, (&AppManagement{}).GetHostDevices(echo.New().NewContext(request, recorder)))
	return recorder
}

func TestGetHostDevicesForbiddenForUser(t *testing.T) {
	answer := getHostDevices(t, false)
	assert.Equal(t, answer.Code, http.StatusForbidden)
	assert.Assert(t, !strings.Contains(answer.Body.String(), "/dev/"), answer.Body.String())
}

func TestGetHostDevicesForOwner(t *testing.T) {
	answer := getHostDevices(t, true)
	assert.Equal(t, answer.Code, http.StatusOK)
	assert.Equal(t, answer.Body.String(), `{"data":[`+
		`{"driver":"panthor","gid":992,"group":"render","kind":"render","path":"/dev/dri/renderD128"},`+
		`{"driver":"","gid":0,"group":"root","kind":"dma_heap","path":"/dev/dma_heap/system"},`+
		`{"driver":"mvx","gid":-1,"kind":"video","name":"linlon-video","path":"/dev/video0"}]}`+"\n")
}
