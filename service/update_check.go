package service

import (
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/docker"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/moby/moby/client"
	"github.com/opencontainers/go-digest"
	"go.uber.org/zap"
)

// Looking at an update without taking it: the images it would run are pulled and compared
// with those the app runs, and the owner is told which vulnerabilities would be gone. A fix
// published for a package says nothing of the image: only the image itself tells.
//
// The app is not touched: no file of it changes, no container is recreated, and the images are
// pulled by digest, which moves no tag. So nothing holds the app meanwhile either.

// ErrNoScanModule: nothing on this box can compare two images.
var ErrNoScanModule = errors.New("the vulnerability scan module is not installed")

const (
	updateCheckKind = "update-check"
	// updateCheckTimeout covers the download and the scans, which wait behind a night's scan.
	updateCheckTimeout = time.Hour
	// updateCheckFresh is how long an answer holds once nothing says the registry still publishes
	// the images it looked at: the publisher may have moved on. A night that finds it does says so.
	updateCheckFresh = 48 * time.Hour
	// updateCheckKept is how long an answer holds at most: the vulnerability database moves too,
	// and may say otherwise of the images compared. The night looks again after updateCheckRedo.
	updateCheckKept = 8 * 24 * time.Hour
	updateCheckRedo = 7 * 24 * time.Hour

	// the states of a check
	updateCheckNone    = "none"
	updateCheckRunning = "running"
	updateCheckDone    = "done"
	updateCheckFailed  = "failed"
)

type updateCheck struct {
	view codegen.UpdateCheck
	// pulled is the images left on the box for the update to come, `name@digest`: the next check
	// removes those it has no use for
	pulled []string
	// refs is every image of the update looked at, `name@digest`, sorted: a night that finds the
	// registry still publishes them does not download them again
	refs []string
	// confirmedAt is the last night that found the answer still holds
	confirmedAt *time.Time
	// seen is every critical or exploited vulnerability the module found in the app's images
	// when the check ended, "imageID vulnID": one found since is reason to look again
	seen []string
}

// UpdateChecksPath keeps the last check of each app across restarts.
var UpdateChecksPath = "/var/lib/casaos/update-checks.json"

// savedCheck is a check as UpdateChecksPath holds it.
type savedCheck struct {
	View        codegen.UpdateCheck `json:"view"`
	Pulled      []string            `json:"pulled,omitempty"`
	Refs        []string            `json:"refs,omitempty"`
	ConfirmedAt *time.Time          `json:"confirmed_at,omitempty"`
	Seen        []string            `json:"seen,omitempty"`
}

// updateChecks is the last check of each app, read from UpdateChecksPath the first time.
var updateChecks = struct {
	sync.Mutex
	loaded bool
	// unreadable is a file that is there and cannot be read: it is never written over
	unreadable bool
	byApp      map[string]updateCheck
}{byApp: map[string]updateCheck{}}

// lockUpdateChecks takes the lock, and reads the file the first time.
func lockUpdateChecks() {
	updateChecks.Lock()
	if updateChecks.loaded {
		return
	}
	updateChecks.loaded = true
	content, err := os.ReadFile(UpdateChecksPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			updateChecks.unreadable = true
			logger.Error("the checks of the updates cannot be read: every app is checked again, and the file is left as it is", zap.Error(err))
		}
		return
	}
	saved := map[string]savedCheck{}
	if err := stdjson.Unmarshal(content, &saved); err != nil {
		// set aside for whoever wants to look, and a new one started
		aside := UpdateChecksPath + ".bad-" + time.Now().UTC().Format("20060102T150405")
		if moved := os.Rename(UpdateChecksPath, aside); moved != nil {
			updateChecks.unreadable = true
		}
		logger.Error("the checks of the updates cannot be read: every app is checked again", zap.Error(err), zap.String("set aside as", aside))
		return
	}
	for app, check := range saved {
		updateChecks.byApp[app] = updateCheck{view: check.View, pulled: check.Pulled, refs: check.Refs, confirmedAt: check.ConfirmedAt, seen: check.Seen}
	}
}

// saveUpdateChecks writes every check. One that runs is written as cut short: after a restart
// it would never end. Held: updateChecks.
func saveUpdateChecks() {
	if updateChecks.unreadable {
		return
	}
	saved := map[string]savedCheck{}
	for app, check := range updateChecks.byApp {
		if check.view.State == updateCheckRunning {
			message := "the check was cut short: this service restarted"
			check.view = codegen.UpdateCheck{State: updateCheckFailed, Message: &message, StartedAt: check.view.StartedAt, FinishedAt: check.view.StartedAt, Images: []codegen.UpdateCheckImage{}, UnchangedIds: []string{}}
			check.refs, check.confirmedAt, check.seen = nil, nil, nil
		}
		saved[app] = savedCheck{View: check.view, Pulled: check.pulled, Refs: check.refs, ConfirmedAt: check.confirmedAt, Seen: check.seen}
	}
	encoded, err := stdjson.MarshalIndent(saved, "", "  ")
	if err == nil {
		err = writeGitFile(UpdateChecksPath, encoded) // temporary file, sync, rename, 0600
	}
	if err != nil {
		logger.Error("the checks of the updates cannot be written, a restart forgets them", zap.Error(err))
	}
}

// UpdateCheckOf is the app's last check: `none` without one, or with one too old to hold.
func UpdateCheckOf(app string) codegen.UpdateCheck {
	lockUpdateChecks()
	defer updateChecks.Unlock()

	check, ok := updateChecks.byApp[app]
	if !ok || check.expired() {
		return codegen.UpdateCheck{State: updateCheckNone, Images: []codegen.UpdateCheckImage{}, UnchangedIds: []string{}}
	}

	return check.view
}

// expired says the answer no longer holds: older than updateCheckKept, or nothing said for
// updateCheckFresh that the registry still publishes what it looked at.
func (c updateCheck) expired() bool {
	finished := c.view.FinishedAt
	if finished == nil {
		return false
	}
	last := *finished
	if c.confirmedAt != nil && c.confirmedAt.After(last) {
		last = *c.confirmedAt
	}

	return time.Since(*finished) > updateCheckKept || time.Since(last) > updateCheckFresh
}

// forgetUpdateCheck drops the app's check: it was about images the app no longer runs.
func forgetUpdateCheck(app string) {
	lockUpdateChecks()
	defer updateChecks.Unlock()
	if _, ok := updateChecks.byApp[app]; ok {
		delete(updateChecks.byApp, app)
		saveUpdateChecks()
	}
}

// StartUpdateCheck looks at the app's update in the background. It is refused while something
// holds the app, and lets it go at once: the scans take minutes, and a backup would give up.
func (a *ComposeApp) StartUpdateCheck() error {
	if !scanModulePresent() {
		return ErrNoScanModule
	}
	end, err := Begin(a.Name, updateCheckKind)
	if err != nil {
		return err
	}
	defer end()
	if appOperationRunning(a.Name, updateCheckKind+"-scan") {
		return ErrAppBusy{App: a.Name, Running: updateCheckKind}
	}
	// the file the update button would write
	ctx := common.WithProperties(context.Background(), map[string]string{})
	newComposeYAML, ctx, err := a.prepareUpdate(ctx)
	if err != nil {
		return err
	}

	// no cleanup takes the images while they are compared
	done := markInProgress(a.Name, updateCheckKind+"-scan")
	started := time.Now()
	lockUpdateChecks()
	before := updateChecks.byApp[a.Name].pulled
	updateChecks.byApp[a.Name] = updateCheck{pulled: before, view: codegen.UpdateCheck{
		State: updateCheckRunning, StartedAt: &started, Images: []codegen.UpdateCheckImage{}, UnchangedIds: []string{},
	}}
	// written at once: after a restart the answer before this one is not taken for its outcome
	saveUpdateChecks()
	updateChecks.Unlock()

	go func() {
		defer done()
		ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
		defer cancel()

		check := a.lookAtUpdate(ctx, newComposeYAML, before)
		finished := time.Now()
		check.view.StartedAt, check.view.FinishedAt = &started, &finished

		lockUpdateChecks()
		defer updateChecks.Unlock()
		// forgotten meanwhile: the app was updated or uninstalled, and this is about what it ran
		if now, ok := updateChecks.byApp[a.Name]; ok && now.view.StartedAt == &started {
			updateChecks.byApp[a.Name] = check
			saveUpdateChecks()
		}
	}()

	return nil
}

// lookAtUpdate is the check itself. before is the images an earlier one left.
func (a *ComposeApp) lookAtUpdate(ctx context.Context, newComposeYAML []byte, before []string) updateCheck {
	// what an earlier check left stays this one's until it is looked at again
	check := updateCheck{pulled: slices.Clone(before), view: codegen.UpdateCheck{Images: []codegen.UpdateCheckImage{}, UnchangedIds: []string{}}}
	failed := func(err error) updateCheck {
		logger.Info("the update could not be checked", zap.Error(err), zap.String("name", a.Name))
		message := err.Error()
		check.view.State, check.view.Message = updateCheckFailed, &message
		return check
	}

	_, cli, err := applyDocker(a.engine())
	if err != nil {
		return failed(err)
	}
	defer cli.Close()

	next, err := a.loadBeside(newComposeYAML)
	if err != nil {
		return failed(err)
	}

	found, err := a.pullCandidates(ctx, cli, next)
	if err != nil {
		check.pulled = append(slices.Clone(before), removeChecked(ctx, cli, a.Name, found.brought)...)
		return failed(err)
	}
	// what an earlier check left is of no use any more, unless this one is of the same image
	stale := []string{}
	check.pulled = found.brought
	for _, ref := range before {
		if slices.Contains(found.refs, ref) {
			check.pulled = append(check.pulled, ref)
		} else {
			stale = append(stale, ref)
		}
	}
	// what could not go stays listed: the next check tries again
	check.pulled = append(check.pulled, removeChecked(ctx, cli, a.Name, stale)...)

	check.view.UnchangedIds = found.unchanged
	check.refs = slices.Compact(slices.Sorted(slices.Values(found.refs)))
	helps := false
	for _, c := range found.candidates {
		for _, old := range c.olds {
			image := compareForCheck(ctx, c, old)
			helps = helps || len(image.FixedIds) > 0
			check.view.Images = append(check.view.Images, image)
		}
	}
	// kept when it fixes something: the update likely follows, and downloads nothing again
	if !helps {
		check.pulled = removeChecked(ctx, cli, a.Name, check.pulled)
	}
	check.view.State = updateCheckDone
	check.seen = seenFindings(ctx, a.Name)

	return check
}

// compareForCheck is what the module says of one image and the one that would replace it.
// Whatever it cannot tell is `unknown`, never a vulnerability left in place.
func compareForCheck(ctx context.Context, c candidateImage, old string) codegen.UpdateCheckImage {
	image := codegen.UpdateCheckImage{
		Service: c.service, Image: c.ref, CurrentId: old, CandidateId: c.id,
		Verdict: verdictUnknown, FixedIds: []string{}, RemainingIds: []string{}, Added: []codegen.BlockedFinding{},
	}
	got, err := compareWithModule(ctx, old, c.id)
	if err == nil && (got.FixedIDs == nil || got.RemainingIDs == nil) {
		err = errors.New("the scan module is too old to say what an update fixes")
	}
	if err != nil {
		reason := err.Error()
		image.Reason = &reason
		return image
	}

	image.Verdict = got.Verdict
	image.FixedIds = append(image.FixedIds, *got.FixedIDs...)
	image.RemainingIds = append(image.RemainingIds, *got.RemainingIDs...)
	image.Added = append(image.Added, got.Added...)

	return image
}

// checkedImages is what pullCandidates found.
type checkedImages struct {
	candidates []candidateImage
	// unchanged is the images the app runs that the update leaves as they are
	unchanged []string
	// refs is every image of the update, `name@digest`, and brought those that were not here
	refs, brought []string
}

// pullCandidates downloads the images of next and says what the update would change. What was
// brought is filled on an error too.
func (a *ComposeApp) pullCandidates(ctx context.Context, cli imageTagger, next *ComposeApp) (found checkedImages, err error) {
	names := map[string]string{} // what the compose file calls each service's image
	pinned := map[string]string{}
	for _, name := range pulledServiceNames(next.Services) {
		service := next.Services[name]
		if service.Image == "" {
			continue
		}
		names[name] = service.Image
		if _, ok := pinned[service.Image]; !ok {
			ref, brought, err := fetchByDigest(ctx, a.engine(), cli, service.Image)
			// downloaded and then not readable is still this check's to remove
			if brought {
				found.brought = append(found.brought, ref)
			}
			if err != nil {
				return found, fmt.Errorf("%s could not be downloaded: %w", service.Image, err)
			}
			pinned[service.Image] = ref
			found.refs = append(found.refs, ref)
		}
		// next is this check's own copy: from here on it names the images by digest
		service.Image = pinned[service.Image]
		next.Services[name] = service
	}

	if found.candidates, err = candidateImages(ctx, cli, a, next); err != nil {
		return found, err
	}
	changes := map[string]bool{}
	for i, c := range found.candidates {
		if name, ok := names[c.service]; ok {
			found.candidates[i].ref = name
		}
		for _, old := range c.olds {
			changes[c.service+" "+old] = true
		}
	}

	listed, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", api.ProjectLabel+"="+a.Name),
	})
	if err != nil {
		return found, err
	}
	found.unchanged = []string{}
	for _, c := range listed.Items {
		// a service the update drops is neither changed nor unchanged: nothing is said of it, nor
		// of one whose image is not here, which candidateImages leaves out
		service, stays := next.Services[c.Labels[api.ServiceLabel]]
		if !stays || changes[c.Labels[api.ServiceLabel]+" "+c.ImageID] || slices.Contains(found.unchanged, c.ImageID) {
			continue
		}
		// unchanged only when it is the very image, or what its tag holds for its platform: an
		// image candidateImages could not read is not said to stay
		if img, err := cli.ImageInspect(ctx, service.Image); err == nil && (img.ID == c.ImageID || runsPulled(ctx, cli, c, service)) {
			found.unchanged = append(found.unchanged, c.ImageID)
		}
	}

	return found, nil
}

// fetchByDigest downloads the image a registry publishes under ref now, without moving the tag,
// and is its `name@digest`. brought is false when it was here already. An image no registry
// publishes is the one this box holds: an update would leave it as it is.
// shortcut: pulled for the box's platform, a service's own `platform:` is not looked at; pass it
// to the pull if an emulated app is ever checked wrong.
func fetchByDigest(ctx context.Context, on engine.Engine, cli imageTagger, ref string) (pinned string, brought bool, err error) {
	pinned, local, err := pinnedRef(ctx, cli, ref)
	if err != nil || local {
		return pinned, false, err
	}
	if _, err := cli.ImageInspect(ctx, pinned); err == nil {
		return pinned, false, nil
	} else if !cerrdefs.IsNotFound(err) {
		return "", false, err
	}
	if err := pullForCheck(ctx, on, pinned); err != nil {
		return "", false, err
	}
	// a pull that brought nothing would read as an image that does not change
	_, err = cli.ImageInspect(ctx, pinned)

	return pinned, true, err
}

// pinnedRef is the `name@digest` a registry publishes under ref now, asked without downloading
// anything. local is true for an image no registry publishes and this box holds: ref itself.
func pinnedRef(ctx context.Context, cli imageTagger, ref string) (pinned string, local bool, err error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", false, err
	}
	var published string
	if digested, ok := named.(reference.Digested); ok {
		published = digested.Digest().String()
	} else if published, err = registryDigestOf(ref); err != nil {
		if errors.Is(err, docker.ErrNotPublished) {
			if _, here := cli.ImageInspect(ctx, ref); here == nil {
				return ref, true, nil
			}
		}
		return "", false, err
	}
	id, err := digest.Parse(published)
	if err != nil {
		return "", false, fmt.Errorf("the registry gave no digest: %w", err)
	}
	exact, err := reference.WithDigest(reference.TrimNamed(named), id)
	if err != nil {
		return "", false, err
	}

	return reference.FamiliarString(exact), false, nil
}

// removeChecked removes images a check brought, by their `name@digest`. One that has a tag by now
// is an update's, one the owner keeps stays, and Docker refuses one a container uses. While
// something holds the app nothing goes, it may be pulling them: the cleanups of the box offer what
// is left.
func removeChecked(ctx context.Context, cli imageTagger, app string, refs []string) (left []string) {
	for _, ref := range refs {
		if !removeOneChecked(ctx, cli, app, ref) {
			left = append(left, ref)
		}
	}

	return left
}

// removeOneChecked removes one, and says it is gone. One that has a tag stays and is said gone:
// it is an update's now, and no check of this app has it to remove any more.
func removeOneChecked(ctx context.Context, cli imageTagger, app, ref string) bool {
	// the look at the kept list and the removal are one step (see imageRemoval), image by image
	imageRemoval.Lock()
	defer imageRemoval.Unlock()
	ctx, done := removalContext(ctx)
	defer done()

	now, err := cli.ImageInspect(ctx, ref)
	if cerrdefs.IsNotFound(err) {
		return true
	}
	// containerd's image store lists the `name@digest` among the tags
	if err != nil || slices.ContainsFunc(now.RepoTags, func(tag string) bool { return !strings.Contains(tag, "@") }) {
		return err == nil
	}
	if isKept, err := keptNow(now.ID); err != nil || isKept {
		return err == nil
	}
	// read last: that store removes the tags of the same name along with the digest
	if held(app) {
		return false
	}
	if _, err := cli.ImageRemove(ctx, ref, client.ImageRemoveOptions{}); err != nil {
		logger.Info("an image downloaded to check an update stays", zap.String("image", ref), zap.Error(err))
		return false
	}

	return true
}

// loadBeside is the app as the compose file given would make it, read from a copy beside the
// app's own for the time of the read: its .env, its relative paths and its other files count.
func (a *ComposeApp) loadBeside(composeYAML []byte) (*ComposeApp, error) {
	f, err := os.CreateTemp(filepath.Dir(a.ComposeFiles[0]), ".update-check-*.yml")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(composeYAML)
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}

	return LoadComposeAppFromConfigFile(a.Name, strings.Join(append([]string{f.Name()}, a.ComposeFiles[1:]...), ","))
}

// pullForCheck pulls an image and says nothing on the bus, where the dashboard would take it
// for an update. The daemon reports a pull that fails on the way in its answer, not as an
// error. A variable so a test can replace it.
var pullForCheck = func(ctx context.Context, on engine.Engine, ref string) error {
	var failed error
	err := docker.PullImage(ctx, on, ref, func(out io.ReadCloser) { failed = pullError(out) })

	return errors.Join(err, failed)
}

// pullError reads the daemon's answer to a pull to its end, and is the error it ended with.
func pullError(out io.Reader) error {
	decoder := stdjson.NewDecoder(out)
	for {
		var message jsonmessage.JSONMessage
		if err := decoder.Decode(&message); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if message.Error != nil {
			return message.Error
		}
	}
}
