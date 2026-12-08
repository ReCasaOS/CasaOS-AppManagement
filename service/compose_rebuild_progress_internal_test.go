package service

import (
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/common"
)

// The plain output of a build names each step as it starts: that is all the card shows of it.
func TestWhichLinesOfABuildAreSteps(t *testing.T) {
	stage, n, total, command, ok := buildStep(`#30 [jarvis-voix 9/18] RUN pip install --no-cache-dir torch==2.7.1`)
	if !ok || stage != "jarvis-voix" || n != 9 || total != 18 || command != "RUN pip install --no-cache-dir torch==2.7.1" {
		t.Fatalf("got %q %d/%d %q %v", stage, n, total, command, ok)
	}

	// a stage of a multi-stage Dockerfile counts on its own
	if stage, _, _, _, ok := buildStep(`#12 [hermes builder 2/5] COPY . .`); !ok || stage != "hermes builder" {
		t.Fatalf("got %q %v", stage, ok)
	}

	for _, line := range []string{
		`#1 [hermes internal] load build definition from Dockerfile.hermes`,
		`#30 CACHED`,
		`#30 0.310 /bin/sh: 1: uv: not found`,
		`#30 DONE 12.4s`,
		``,
	} {
		if _, _, _, _, ok := buildStep(line); ok {
			t.Fatalf("%q is no step", line)
		}
	}
}

func TestABuildTellsTheCardWhichStepItIsOn(t *testing.T) {
	said := []map[string]string{}
	progress := newBuildProgress(func(properties map[string]string) { said = append(said, properties) })
	progress.throttler.InvokeInterval = 0

	// in pieces, as a pipe delivers it: a line is read once it is whole
	_, _ = progress.Write([]byte("#5 [hermes 1/3] FROM nousresearch/hermes-agent:latest\n#6 [herm"))
	_, _ = progress.Write([]byte("es 2/3] RUN uv pip install honcho-ai\n#7 [jarvis-voix 1/1] FROM python:3.12\n#7 CACHED\n"))

	if len(said) != 3 {
		t.Fatalf("one event a step, got %d: %v", len(said), said)
	}
	first, last := said[0], said[2]
	if first[common.PropertyTypeAppInstallStep.Name] != InstallStepBuild {
		t.Fatalf("the step is the build, got %v", first)
	}
	if first[common.PropertyTypeImageName.Name] != "hermes 1/3 · FROM nousresearch/hermes-agent:latest" {
		t.Fatalf("got %q", first[common.PropertyTypeImageName.Name])
	}
	// hermes 2 of 3 and jarvis-voix 1 of 1: 3 of 4 steps begun
	if last[common.PropertyTypeAppProgress.Name] != "75" {
		t.Fatalf("got %q", last[common.PropertyTypeAppProgress.Name])
	}
}

// A build writes hundreds of lines a second: the card hears of the latest step, not of each.
func TestABuildDoesNotFloodTheCard(t *testing.T) {
	said := 0
	progress := newBuildProgress(func(map[string]string) { said++ })
	progress.throttler.InvokeInterval = time.Hour
	progress.throttler.LastInvokeTime = time.Now()

	for range 50 {
		_, _ = progress.Write([]byte("#5 [hermes 1/3] RUN true\n"))
	}
	if said != 0 {
		t.Fatalf("got %d events", said)
	}
}

func TestALongBuildCommandIsCutForTheCard(t *testing.T) {
	said := map[string]string{}
	progress := newBuildProgress(func(properties map[string]string) { said = properties })
	progress.throttler.InvokeInterval = 0

	long := "RUN "
	for range 100 {
		long += "échantillon "
	}
	_, _ = progress.Write([]byte("#5 [hermes 1/3] " + long + "\n"))

	if got := []rune(said[common.PropertyTypeImageName.Name]); len(got) != buildStepShown+1 || got[len(got)-1] != '…' {
		t.Fatalf("cut at %d runes with an ellipsis, got %d", buildStepShown, len(got))
	}
}
