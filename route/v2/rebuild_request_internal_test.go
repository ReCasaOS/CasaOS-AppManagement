package v2

import (
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"gotest.tools/v3/assert"
)

func TestStartRebuildCarriesModeAndData(t *testing.T) {
	clone := codegen.RebuildRequestMode("clone")
	yes := true
	body := codegen.RebuildRequest{Destination: "nas", BoxStamp: "b", Mode: &clone, Apps: []struct {
		Data  *bool  `json:"data,omitempty"`
		Name  string `json:"name"`
		Stamp string `json:"stamp"`
	}{{Name: "a", Stamp: "s", Data: &yes}, {Name: "b", Stamp: "s"}}}

	got := rebuildRequestFrom(body)
	assert.Equal(t, got.Mode, service.RebuildModeClone)
	assert.DeepEqual(t, got.Apps, []service.RebuildApp{{Name: "a", Stamp: "s", Data: true}, {Name: "b", Stamp: "s"}})
}

func TestStartRebuildWithoutModeRebuilds(t *testing.T) {
	got := rebuildRequestFrom(codegen.RebuildRequest{Destination: "nas", BoxStamp: "b"})
	assert.Equal(t, got.Mode, "")
}
