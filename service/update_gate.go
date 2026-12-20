package service

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-Common/external"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"go.uber.org/zap"
)

// Before an update recreates the containers, the optional scan module is asked whether the
// new images carry more critical vulnerabilities than the ones running. Only a clear
// "worse" stops the update: no module, an old module, an error, a scan that is not done in
// time all let it through. A broken scan must never freeze app updates.

// BlockedImage is one service whose new image is worse than the one it runs.
type BlockedImage struct {
	Service     string                   `json:"service"` // compose service
	Image       string                   `json:"image"`   // reference in the new compose
	RepoDigests []string                 `json:"repo_digests"`
	ID          string                   `json:"id"` // ImageID of the candidate
	Current     int                      `json:"current"`
	Candidate   int                      `json:"candidate"`
	Added       []codegen.BlockedFinding `json:"added"`
}

// UpdateBlockedError is what checkCandidates returns when an update is refused.
type UpdateBlockedError struct{ Images []BlockedImage }

func (e *UpdateBlockedError) Error() string {
	more := 0
	for _, i := range e.Images {
		more += i.Candidate - i.Current
	}

	noun := "vulnerabilities"
	if more == 1 {
		noun = "vulnerability"
	}

	return fmt.Sprintf("the new version has %d more critical %s than the one installed", more, noun)
}

// gateTimeout covers the whole app, all its services together.
var gateTimeout = 10 * time.Minute

// moduleReadTimeout bounds a read of what the module keeps. A variable so a test can shorten it.
var moduleReadTimeout = time.Minute

const (
	vulnScanURLFile = "vuln-scan.url"
	updateUnchecked = "update-unchecked"
	verdictWorse    = "worse"
	verdictNotWorse = "not_worse"
	verdictUnknown  = "unknown"
)

// imageComparison is what the module says of two images.
type imageComparison struct {
	Verdict           string                   `json:"verdict"`
	CurrentCritical   int                      `json:"current_critical"`
	CandidateCritical int                      `json:"candidate_critical"`
	Added             []codegen.BlockedFinding `json:"added"`
	// the vulnerabilities of the current image gone from the candidate, or still in it; nil
	// from a module that does not say it
	FixedIDs     *[]string `json:"fixed_ids"`
	RemainingIDs *[]string `json:"remaining_ids"`
	Reason       string    `json:"reason"`
}

// compareImages is compareWithModule in the words of the gate. A variable so a test can
// replace it.
var compareImages = func(ctx context.Context, current, candidate string) (string, int, int, []codegen.BlockedFinding, error) {
	c, err := compareWithModule(ctx, current, candidate)
	return c.Verdict, c.CurrentCritical, c.CandidateCritical, c.Added, err
}

// compareWithModule asks the module. A variable so a test can replace it. Any answer but a
// 200 is an error (an older module, without the route, answers 400 from its request
// validation); an "unknown" verdict comes with its reason as the error.
var compareWithModule = func(ctx context.Context, current, candidate string) (imageComparison, error) {
	var d imageComparison
	body, _ := json.Marshal(map[string]string{"current": current, "candidate": candidate})
	if err := callModule(ctx, http.MethodPost, "/v2/vuln_scan/compare", body, &d); err != nil {
		return imageComparison{}, err
	}
	if d.Verdict == verdictUnknown {
		reason := d.Reason
		if reason == "" {
			reason = "the scan module could not tell"
		}
		return d, errors.New(reason)
	}

	return d, nil
}

// callModule asks the scan module on this box, with the internal secret, and decodes the `data`
// of its answer into out. Any answer but a 200 is an error.
func callModule(ctx context.Context, method, path string, body []byte, out any) error {
	// a read answers from what the module keeps: one that stalls must not hold its caller (the
	// night's checks wait on it under a lock). A compare scans, its caller sets the limit.
	if method == http.MethodGet {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, moduleReadTimeout)
		defer cancel()
	}
	base, err := os.ReadFile(filepath.Join(config.CommonInfo.RuntimePath, vulnScanURLFile))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSpace(string(base))+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	// the internal secret goes to the module on this box, nowhere else
	if h := req.URL.Hostname(); req.URL.Scheme != "http" || (h != "127.0.0.1" && h != "::1" && h != "localhost") {
		return fmt.Errorf("the scan module address is not on loopback: %s", req.URL.Redacted())
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := external.InternalRequestEditor(config.CommonInfo.RuntimePath)(ctx, req); err != nil {
		return err
	}

	// no timeout of its own: the scans take seconds to minutes, ctx carries the limit.
	// A redirect is not followed: it would carry the secret elsewhere.
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := noRedirect.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the scan module answered %d", res.StatusCode)
	}

	var answer struct {
		Data stdjson.RawMessage `json:"data"`
	}
	if err := stdjson.NewDecoder(io.LimitReader(res.Body, 64<<20)).Decode(&answer); err != nil {
		return err
	}

	return stdjson.Unmarshal(answer.Data, out)
}

// scanModulePresent says the scan module is installed: it writes its address on this box.
func scanModulePresent() bool {
	_, err := os.Stat(filepath.Join(config.CommonInfo.RuntimePath, vulnScanURLFile))
	return err == nil
}

// candidateImage is the image an update would run for a service, and the images its
// containers run now, none of them the candidate.
type candidateImage struct {
	service, ref string
	id           string
	repoDigests  []string
	olds         []string
}

// candidateImages is, sorted by service, the images an update would change once its images
// are pulled: what the tags of next point at now, beside what the containers of running run.
func candidateImages(ctx context.Context, cli imageTagger, running *ComposeApp, next *ComposeApp) ([]candidateImage, error) {
	current := map[string]container.Summary{}
	replicas := map[string][]container.Summary{} // what compose may recreate: no `compose run` leftover
	listed, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", api.ProjectLabel+"="+running.Name),
	})
	if err != nil {
		return nil, err
	}
	for _, c := range listed.Items {
		service := c.Labels[api.ServiceLabel]
		if service == "" || c.ImageID == "" {
			continue
		}
		// what the service runs: a replica, a `compose run` leftover only when there is none
		if c.Labels[api.OneoffLabel] != "True" {
			replicas[service] = append(replicas[service], c)
			current[service] = c
		} else if _, ok := current[service]; !ok {
			current[service] = c
		}
	}

	names := make([]string, 0, len(next.Services))
	for name := range next.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	var found []candidateImage
	for _, name := range names {
		ref := next.Services[name].Image
		ctr, ok := current[name]
		if ref == "" || !ok {
			continue
		}
		inspected, err := cli.ImageInspect(ctx, ref)
		// the same image for its platform is no candidate, whatever its index says (CasaOS#310).
		// Unpinned, compose labels with the box's platform but creates for the project's
		// DOCKER_DEFAULT_PLATFORM: the label then says nothing of what it would create.
		service := next.Services[name]
		labelsWhatItCreates := service.Platform != "" || next.Environment["DOCKER_DEFAULT_PLATFORM"] == ""
		on := replicas[name]
		if len(on) == 0 {
			on = []container.Summary{ctr} // a `compose run` leftover only
		}
		if err != nil || inspected.ID == "" || allOn(on, inspected.ID) ||
			labelsWhatItCreates && allRunPulled(ctx, cli, replicas[name], service) {
			continue
		}
		// compared with each image a replica runs that is not the candidate already
		var olds []string
		for _, c := range on {
			if c.ImageID != inspected.ID && !slices.Contains(olds, c.ImageID) {
				olds = append(olds, c.ImageID)
			}
		}
		found = append(found, candidateImage{service: name, ref: ref, id: inspected.ID, repoDigests: inspected.RepoDigests, olds: olds})
	}
	return found, nil
}

// checkCandidates compares, service by service, the image the app runs with the one the
// update pulled. It returns nil or *UpdateBlockedError, nothing else. A variable so a test
// can replace it.
var checkCandidates = func(ctx context.Context, cli imageTagger, running *ComposeApp, next *ComposeApp) error {
	if !scanModulePresent() {
		return nil
	}

	// containers that cannot be listed are none to compare: the update goes on. Found before
	// the gate's limit starts, so a slow inspection cannot use up the time of the scans
	candidates, _ := candidateImages(ctx, cli, running, next)

	ctx, cancel := context.WithTimeout(ctx, gateTimeout)
	defer cancel()

	var blocked []BlockedImage
	published, noted := false, false
	unchecked := func(reason string) {
		if !noted {
			noted = true
			RecordAppEvent(running.Name, updateUnchecked, "", "", reason)
		}
	}
services:
	for _, next := range candidates {
		if !published {
			published = true
			PublishInstallStep(ctx, InstallStepCheck)
		}
		for _, old := range next.olds {
			verdict, cur, cand, added, err := compareImages(ctx, old, next.id)
			if ctx.Err() != nil {
				unchecked("the scan did not finish in time")
				break services
			}
			if verdict == verdictWorse && err == nil {
				blocked = append(blocked, BlockedImage{
					Service: next.service, Image: next.ref, RepoDigests: next.repoDigests, ID: next.id,
					Current: cur, Candidate: cand, Added: added,
				})
				break
			}
			if verdict != verdictNotWorse || err != nil {
				reason := "the scan module could not tell"
				if err != nil {
					reason = err.Error()
				}
				logger.Info("an image could not be compared before the update", zap.String("app", running.Name), zap.String("service", next.service), zap.String("reason", reason))
				// only the module's own "unknown" goes to the app's journal: one that cannot be
				// reached or is too old would write a line on every update
				if verdict == verdictUnknown {
					unchecked(reason)
				}
			}
		}
	}

	if len(blocked) > 0 {
		return &UpdateBlockedError{Images: blocked}
	}

	return nil
}
