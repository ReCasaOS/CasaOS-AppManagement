package service

import (
	"regexp"
	"testing"

	"gotest.tools/v3/assert"
)

const (
	aNonce     = "0123456789abcdef0123456789abcdef"
	otherNonce = "ffffffffffffffffffffffffffffffff"
)

func TestModuleCommandIsTheCoreUnit(t *testing.T) {
	assert.DeepEqual(t, moduleCommand("install", "virt", aNonce), []string{
		"systemd-run", "--quiet", "--no-block", "--collect", "--unit=casaos-module-virt.service",
		"--property=Type=exec", "--property=KillMode=mixed", "--property=TimeoutStopSec=420",
		"--setenv=CASAOS_MODULE_NONCE=" + aNonce, "--",
		"/usr/bin/casaos", "module", "install", "virt", "--yes",
	})
}

func TestParseModuleResult(t *testing.T) {
	log := "CASAOS_MODULE_STEP " + aNonce + " virt packages begin 2026-12-06T10:00:00Z\n" +
		"| Reading package lists...\n" +
		"| CASAOS_MODULE_RESULT " + aNonce + " virt ok - - - 2026-12-06T10:00:00Z\n" +
		"CASAOS_MODULE_RESULT " + otherNonce + " virt ok - - - 2026-12-06T10:00:00Z\n" +
		"CASAOS_MODULE_RESULT " + aNonce + " virt failed packages packages_failed rollback_incomplete 2026-12-06T10:05:00Z\n" +
		"CASAOS_MODULE_RESULT " + aNonce + " virt ok - - - 2026-12-06T10:06:00Z\n"
	result, found, seen := parseModuleResult([]byte(log), "virt", aNonce)
	assert.Assert(t, found && seen)
	assert.DeepEqual(t, result, moduleResult{Kind: "failed", Step: "packages", Code: "packages_failed", Undo: "rollback_incomplete"})

	result, found, seen = parseModuleResult([]byte("CASAOS_MODULE_RESULT "+aNonce+" mcp refused - busy - 2026-12-06T10:00:00Z\n"), "mcp", aNonce)
	assert.Assert(t, found && seen)
	assert.DeepEqual(t, result, moduleResult{Kind: "refused", Code: "busy"})

	_, found, seen = parseModuleResult([]byte("CASAOS_MODULE_STEP "+aNonce+" virt packages begin 2026-12-06T10:00:00Z\n"), "virt", aNonce)
	assert.Assert(t, !found && seen, "a run that wrote and has not said its result")

	for name, log := range map[string]string{
		"another run":       "CASAOS_MODULE_RESULT " + otherNonce + " virt ok - - - 2026-12-06T10:00:00Z\n",
		"another module":    "CASAOS_MODULE_RESULT " + aNonce + " mcp ok - - - 2026-12-06T10:00:00Z\n",
		"too few fields":    "CASAOS_MODULE_RESULT " + aNonce + " virt ok - -\n",
		"not a result kind": "CASAOS_MODULE_RESULT " + aNonce + " virt maybe - - - 2026-12-06T10:00:00Z\n",
		"empty":             "",
	} {
		_, found, _ := parseModuleResult([]byte(log), "virt", aNonce)
		assert.Assert(t, !found, name)
	}
	_, _, seen = parseModuleResult([]byte("CASAOS_MODULE_RESULT "+otherNonce+" virt ok - - - 2026-12-06T10:00:00Z\n"), "virt", aNonce)
	assert.Assert(t, !seen)
}

func TestModuleNonceIs32HexDigits(t *testing.T) {
	a, err := newModuleNonce()
	assert.NilError(t, err)
	b, err := newModuleNonce()
	assert.NilError(t, err)
	assert.Assert(t, regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(a), a)
	assert.Assert(t, a != b)
}

func TestTheAssistantIsNotStartedWithWordsItDoesNotKnow(t *testing.T) {
	m := systemdModules{}
	assert.ErrorContains(t, m.Start("install", "../x", aNonce), "not a module")
	assert.ErrorContains(t, m.Start("update", "virt", aNonce), "not a module")
	assert.ErrorContains(t, m.Start("install", "virt", "short"), "not a module")
	assert.Equal(t, m.Unit("../x"), "")
}

func TestTheUnitOfAModuleIsReadFromItsFiche(t *testing.T) {
	moduleDirs(t)
	writeFiches(t, map[string]string{
		"mcp.json":  `{"name":"mcp","unit":"casaos-mcp.service"}`,
		"virt.json": `{"name":"virt","unit":"x; rm -rf /"}`,
		"bad.json":  `{not json`,
	})
	m := systemdModules{}
	assert.Equal(t, m.Unit("mcp"), "casaos-mcp.service")
	assert.Equal(t, m.Unit("virt"), "")
	assert.Equal(t, m.Unit("bad"), "")
	assert.Equal(t, m.Unit("absent"), "")
}
