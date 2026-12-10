package common

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `casaos-app-management -v` and its migration tool answer what GoReleaser stamped,
// not the default: each of their builds in .goreleaser.yaml must carry the stamp.
func TestTheReleaseBuildStampsTheVersion(t *testing.T) {
	config, err := os.ReadFile(filepath.Join("..", ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	builds := 0
	for _, build := range strings.Split(string(config), "  - id: ")[1:] {
		// the other two commands print no version
		if strings.Contains(build, "./cmd/appfile2compose") || strings.Contains(build, "./cmd/validator") {
			continue
		}
		builds++
		if !strings.Contains(build, "-X github.com/ReCasaOS/CasaOS-AppManagement/common.AppManagementVersion={{.Version}}") {
			t.Errorf("a build does not stamp the version: %s", strings.Fields(build)[0])
		}
	}

	if builds == 0 {
		t.Fatal("no build in .goreleaser.yaml: has it moved?")
	}
}
