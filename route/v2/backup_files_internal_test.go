package v2

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
)

func chosenFilesCall(t *testing.T, owner bool, body string, call func(*AppManagement, echo.Context) error) int {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	request.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	if owner {
		request = internalRequest(t, request)
	} else {
		was := config.CommonInfo.RuntimePath
		config.CommonInfo.RuntimePath = t.TempDir() // no user-service answers here: every account is a user
		t.Cleanup(func() { config.CommonInfo.RuntimePath = was })
		request.Header.Set("user_id", "2")
	}
	recorder := httptest.NewRecorder()
	if err := call(&AppManagement{}, echo.New().NewContext(request, recorder)); err != nil {
		t.Fatal(err)
	}

	return recorder.Code
}

// The chosen files are the owner's: their list, their backup, their restore and a look inside.
func TestTheChosenFilesAreTheOwnersOnly(t *testing.T) {
	was := service.FilesBackupPathsPath
	service.FilesBackupPathsPath = filepath.Join(t.TempDir(), "extra-paths.json")
	t.Cleanup(func() { service.FilesBackupPathsPath = was })

	calls := map[string]func(*AppManagement, echo.Context) error{
		"list":   func(a *AppManagement, c echo.Context) error { return a.BackupExtraPaths(c) },
		"set":    func(a *AppManagement, c echo.Context) error { return a.SetBackupExtraPaths(c) },
		"backup": func(a *AppManagement, c echo.Context) error { return a.BackupFiles(c) },
		"restore": func(a *AppManagement, c echo.Context) error {
			return a.RestoreBackup(c)
		},
		"browse": func(a *AppManagement, c echo.Context) error {
			return a.BrowseBackup(c, "nas", service.FilesBackupName, "s", codegen.BrowseBackupParams{})
		},
		"delete": func(a *AppManagement, c echo.Context) error {
			return a.DeleteBackupRun(c, "nas", service.FilesBackupName, "s")
		},
		// a destination that ignores case holds the same folder under another case
		"browse in capitals": func(a *AppManagement, c echo.Context) error {
			return a.BrowseBackup(c, "nas", "CASAOS-FILES", "s", codegen.BrowseBackupParams{})
		},
		"browse with spaces": func(a *AppManagement, c echo.Context) error {
			return a.BrowseBackup(c, "nas", " casaos-files ", "s", codegen.BrowseBackupParams{})
		},
		"delete in capitals": func(a *AppManagement, c echo.Context) error {
			return a.DeleteBackupRun(c, "nas", "Casaos-Files", "s")
		},
	}
	bodies := map[string]string{
		"set": `{"paths":[]}`, "backup": `{"destination":"nas"}`,
		"restore": `{"destination":"nas","app":"casaos-files","stamp":"s","paths":["binds/1/fstab"]}`,
	}
	for name, call := range calls {
		if code := chosenFilesCall(t, false, bodies[name], call); code != http.StatusForbidden {
			t.Errorf("%s by an account that is not the owner: %d, want 403", name, code)
		}
	}

	if code := chosenFilesCall(t, true, "", calls["list"]); code != http.StatusOK {
		t.Errorf("the owner lists them: %d", code)
	}
	for _, body := range []string{`{"paths":["etc/fstab"]}`, `{"paths":["/"]}`, `{"path":[]}`, `{"paths":[],"x":1}`, `{}`} {
		if code := chosenFilesCall(t, true, body, calls["set"]); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
	// nothing chosen: said now, not from the background
	if code := chosenFilesCall(t, true, `{"destination":"nas"}`, calls["backup"]); code != http.StatusBadRequest {
		t.Errorf("a backup of nothing: %d, want 400", code)
	}
	if code := chosenFilesCall(t, true, `{}`, calls["backup"]); code != http.StatusBadRequest {
		t.Errorf("a backup with no destination: %d, want 400", code)
	}
	// aside or in place, and for the chosen files only
	for _, body := range []string{
		`{"destination":"nas","app":"casaos-files","stamp":"s","paths":["binds/1/fstab"],"into":"over"}`,
		`{"destination":"nas","app":"casaos-files","stamp":"s","paths":["binds/../../etc"],"into":"in_place"}`,
		`{"destination":"nas","app":"blog","stamp":"s","paths":["volumes/data/x"],"into":"aside"}`,
	} {
		if code := chosenFilesCall(t, true, body, calls["restore"]); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
	if code := chosenFilesCall(t, false, "", func(a *AppManagement, c echo.Context) error { return a.EmptyBackupFilesRestored(c) }); code != http.StatusForbidden {
		t.Errorf("emptying what was put aside by an account that is not the owner: %d, want 403", code)
	}
	// never whole
	if code := chosenFilesCall(t, true, `{"destination":"nas","app":"casaos-files","stamp":"s"}`, calls["restore"]); code != http.StatusBadRequest {
		t.Errorf("a whole restore of the chosen files: %d, want 400", code)
	}
}
