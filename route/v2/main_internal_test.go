package v2

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/service"
)

// TestMain keeps the update checks of these tests off the box's own file: the store is read
// once per process, so it is pointed away before any test reads it.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "update-checks")
	if err != nil {
		panic(err)
	}
	service.UpdateChecksPath = filepath.Join(dir, "update-checks.json")
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
