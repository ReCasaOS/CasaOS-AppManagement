package service

import (
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"gotest.tools/v3/assert"
)

// ComposeApp.apply parses the text a settings save (and a .env save) writes, without
// interpolation: a port kept in the short syntax with a .env reference (#285) must pass it.
func TestApplyParsesAPortKeptWithAReference(t *testing.T) {
	logger.LogInitConsoleOnly()

	text := "name: musikat\nservices:\n  musikat:\n    image: i\n    ports:\n      - \"${API_PORT:-8000}:${API_PORT:-8000}\"\n      - \"${A}:${B}/udp\"\n"
	dir := writeStack(t, map[string]string{"docker-compose.yml": text, ".env": "API_PORT=8582\nA=1\nB=2\n"})

	app, err := newComposeAppFromYAML([]byte(text), true, true, nil, dir, nil, map[string]string{"API_PORT": "8582", "A": "1", "B": "2"}, nil)
	assert.NilError(t, err)
	assert.Equal(t, app.Services["musikat"].Ports[0].Published, "${API_PORT:-8000}") // nothing substituted
	assert.Equal(t, len(app.Services["musikat"].Ports), 2)

	// a reference in a volume's container path parses here as it did before
	withVolume := text + "    volumes:\n      - /srv:/data/${SUBDIR}\n"
	_, err = newComposeAppFromYAML([]byte(withVolume), true, true, nil, dir, nil, map[string]string{"API_PORT": "8582", "A": "1", "B": "2"}, nil)
	assert.NilError(t, err)

	// the app's own apply: a settings save of that text, and a .env save of it
	a := &ComposeApp{Name: "musikat", WorkingDir: dir, ComposeFiles: []string{filepath.Join(dir, "docker-compose.yml")}}
	dotEnv, err := a.DotEnv()
	assert.NilError(t, err)
	_, err = newComposeAppFromYAML([]byte(text), true, true, nil, a.WorkingDir, nil, dotEnv, nil)
	assert.NilError(t, err)
}
