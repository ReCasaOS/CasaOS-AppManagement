package v2

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

func putSchedules(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()

	request := httptest.NewRequest(http.MethodPut, "/v2/app_management/backup/schedules", strings.NewReader(body))
	request.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	recorder := httptest.NewRecorder()
	assert.NilError(t, (&AppManagement{}).SetBackupSchedules(echo.New().NewContext(request, recorder), codegen.SetBackupSchedulesParams{}))

	return recorder
}

func savedName(t *testing.T) string {
	t.Helper()

	saved, err := service.BackupSchedules()
	assert.NilError(t, err)
	assert.Equal(t, len(saved), 1)

	return saved[0].Name
}

const namedRow = `[{"app":"jellyfin","destination":"offsite","every":"daily","at":"03:00","enabled":true%s}]`

func TestAScheduleKeepsItsNameWhenTheBodyLeavesItOut(t *testing.T) {
	schedulesIn(t, []service.BackupSchedule{{
		Name: "Jellyfin Daily", App: "jellyfin", Destination: "offsite", Every: service.ScheduleDaily, At: "03:00",
	}})

	// An older screen, or a Fleet master from before names, sends no name at all.
	assert.Equal(t, putSchedules(t, strings.Replace(namedRow, "%s", "", 1)).Code, http.StatusOK)
	assert.Equal(t, savedName(t), "Jellyfin Daily")
}

func TestAScheduleNameIsRenamedAndClearedAndTrimmed(t *testing.T) {
	schedulesIn(t, []service.BackupSchedule{{
		Name: "Jellyfin Daily", App: "jellyfin", Destination: "offsite", Every: service.ScheduleDaily, At: "03:00",
	}})

	assert.Equal(t, putSchedules(t, strings.Replace(namedRow, "%s", `,"name":"  Critical Daily Backups "`, 1)).Code, http.StatusOK)
	assert.Equal(t, savedName(t), "Critical Daily Backups")

	assert.Equal(t, putSchedules(t, strings.Replace(namedRow, "%s", `,"name":""`, 1)).Code, http.StatusOK)
	assert.Equal(t, savedName(t), "")
}

func TestAScheduleNameTooLongOrOnTwoLinesIsRefused(t *testing.T) {
	schedulesIn(t, []service.BackupSchedule{{
		Name: "Keep me", App: "jellyfin", Destination: "offsite", Every: service.ScheduleDaily, At: "03:00",
	}})

	assert.Equal(t, putSchedules(t, strings.Replace(namedRow, "%s", `,"name":"`+strings.Repeat("é", 61)+`"`, 1)).Code, http.StatusBadRequest)
	assert.Equal(t, putSchedules(t, strings.Replace(namedRow, "%s", `,"name":"`+strings.Repeat("é", 60)+`"`, 1)).Code, http.StatusOK)

	for _, name := range []string{`one\ntwo`, `one\rtwo`, `tab\there`, `one\u2028two`, `one\u2029two`} {
		assert.Equal(t, putSchedules(t, strings.Replace(namedRow, "%s", `,"name":"`+name+`"`, 1)).Code, http.StatusBadRequest, name)
	}
}

func TestTwoRowsOfOneAppAndDestinationEachKeepTheirName(t *testing.T) {
	schedulesIn(t, []service.BackupSchedule{
		{Name: "Daily", App: "jellyfin", Destination: "offsite", Every: service.ScheduleDaily, At: "03:00"},
		{Name: "Weekly", App: "jellyfin", Destination: "offsite", Every: service.ScheduleWeekly, At: "04:00"},
	})

	body := `[{"app":"jellyfin","destination":"offsite","every":"daily","at":"03:00"},{"app":"jellyfin","destination":"offsite","every":"weekly","at":"04:00"}]`
	assert.Equal(t, putSchedules(t, body).Code, http.StatusOK)

	saved, err := service.BackupSchedules()
	assert.NilError(t, err)
	assert.Equal(t, len(saved), 2)
	assert.Equal(t, saved[0].Name+"/"+saved[1].Name, "Daily/Weekly")
}

func TestTheNameReachesTheListing(t *testing.T) {
	out := toCodegenSchedule(service.BackupSchedule{Name: "Jellyfin Daily", App: "jellyfin", Destination: "offsite", Every: service.ScheduleDaily, At: "03:00"}, time.Now())
	assert.Equal(t, *out.Name, "Jellyfin Daily")
}
