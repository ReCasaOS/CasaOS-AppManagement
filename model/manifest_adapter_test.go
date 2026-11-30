package model_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/model"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/stretchr/testify/assert"
	"gopkg.in/yaml.v3"
)

func TestCompose(t *testing.T) {
	var legacyApp model.CustomizationPostData

	err := json.Unmarshal([]byte(common.SampleLegacyAppfileExportJSON), &legacyApp)
	assert.NoError(t, err)

	compose := legacyApp.Compose()
	assert.Equal(t, strings.ToLower(legacyApp.ContainerName), compose.Name)

	tmpDir, err := os.MkdirTemp("", "test-compose-*")
	assert.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	buf, err := yaml.Marshal(compose)
	assert.NoError(t, err)

	yamlFilePath := filepath.Join(tmpDir, "docker-compose.yaml")
	err = os.WriteFile(yamlFilePath, buf, 0o600)
	assert.NoError(t, err)

	composeApp, err := service.LoadComposeAppFromConfigFile("test", yamlFilePath)
	assert.NoError(t, err)

	assert.NotNil(t, composeApp)
}

func TestAPortPastTheRangeIsRefused(t *testing.T) {
	for _, port := range []string{"65536", "-1", "4294967376", "http"} {
		if _, err := (&model.PortMap{ContainerPort: port}).ServicePortConfig(); err == nil {
			t.Errorf("the port %q was accepted", port)
		}
	}
	if got, err := (&model.PortMap{ContainerPort: "8080"}).ServicePortConfig(); err != nil || got.Target != 8080 {
		t.Errorf("the port 8080 gave %v, %v", got.Target, err)
	}
}
