package v2_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	v2 "github.com/ReCasaOS/CasaOS-AppManagement/route/v2"
	"github.com/deepmap/oapi-codegen/pkg/middleware"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/labstack/echo/v4"
	"gotest.tools/v3/assert"
)

// A client may add a charset to the content type: the compose file is still read as sent, on the two
// routes that take one, behind the OpenAPI validator of route/v2.go.
func TestYAMLfromRequestContentType(t *testing.T) {
	const compose = "name: jarvis # kept\nservices:\n  web:\n    image: nginx\n"

	swagger, err := codegen.GetSwagger()
	assert.NilError(t, err)
	server, err := url.Parse(swagger.Servers[0].URL)
	assert.NilError(t, err)
	base := strings.TrimRight(server.Path, "/")

	e := echo.New()
	e.Use(middleware.OapiRequestValidatorWithOptions(swagger, &middleware.Options{
		Options: openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
	}))
	read := func(ctx echo.Context) error {
		buf, err := v2.YAMLfromRequest(ctx)
		if err != nil {
			return err
		}
		return ctx.String(http.StatusOK, string(buf))
	}
	e.PUT(base+"/compose/:id", read)
	e.POST(base+"/compose", read)

	for _, route := range [][2]string{{http.MethodPut, "/compose/jarvis"}, {http.MethodPost, "/compose"}} {
		for contentType, code := range map[string]int{
			"application/yaml":                http.StatusOK,
			"application/yaml; charset=utf-8": http.StatusOK,
			"application/yaml;charset=UTF-8":  http.StatusOK,
			"text/plain":                      http.StatusBadRequest,
		} {
			req := httptest.NewRequest(route[0], base+route[1], strings.NewReader(compose))
			req.Header.Set(echo.HeaderContentType, contentType)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assert.Check(t, rec.Code == code, "%s %q: %d %s", route[0], contentType, rec.Code, rec.Body.String())
			if code == http.StatusOK {
				assert.Check(t, rec.Body.String() == compose, "%s %q: %s", route[0], contentType, rec.Body.String())
			}
		}
	}
}
