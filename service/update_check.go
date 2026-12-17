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
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/moby/moby/client"
	"go.uber.org/zap"
)

// Looking at an update without taking it: the images it would run are pulled and compared
// with those the app runs, and the owner is told which vulnerabilities would be gone. A fix
// published for a package says nothing of the image: only the image itself tells.
//
// The app is not touched: no file of it changes, no container is recreated, and each tag the
// pull moved is pointed back at once, before the scans, which take minutes.

// ErrNoScanModule: nothing on this box can compare two images.
var ErrNoScanModule = errors.New("the vulnerability scan module is not installed")

const (
	// updateCheckTimeout covers the download and the scans, which wait behind a night's scan.
	updateCheckTimeout = time.Hour
	// updateCheckKept is how long an answer holds: the publisher may have moved on since.
	updateCheckKept = 24 * time.Hour

	// the states of a check
	updateCheckNone    = "none"
	updateCheckRunning = "running"
	updateCheckDone    = "done"
	updateCheckFailed  = "failed"
)

type updateCheck struct {
	view codegen.UpdateCheck
	// pulled is the images left on the box for the update to come, removed by the next check
	pulled []string
}

// updateChecks is the last check of each app.
// shortcut: in memory, a restart of this service forgets them; a file if that is missed.
var updateChecks = struct {
	sync.Mutex
	byApp map[string]updateCheck
}{byApp: map[string]updateCheck{}}

// UpdateCheckOf is the app's last check: `none` without one, or with one too old to hold.
func UpdateCheckOf(app string) codegen.UpdateCheck {
	updateChecks.Lock()
	defer updateChecks.Unlock()

	check, ok := updateChecks.byApp[app]
	if !ok || check.view.FinishedAt != nil && time.Since(*check.view.FinishedAt) > updateCheckKept {
		return codegen.UpdateCheck{State: updateCheckNone, Images: []codegen.UpdateCheckImage{}, UnchangedIds: []string{}}
	}

	return check.view
}

// forgetUpdateCheck drops the app's check: it was about images the app no longer runs.
func forgetUpdateCheck(app string) {
	updateChecks.Lock()
	defer updateChecks.Unlock()
	delete(updateChecks.byApp, app)
}

// StartUpdateCheck looks at the app's update in the background, holding the app meanwhile.
func (a *ComposeApp) StartUpdateCheck() error {
	if !scanModulePresent() {
		return ErrNoScanModule
	}
	end, err := Begin(a.Name, "update-check")
	if err != nil {
		return err
	}
	// the file the update button would write
	ctx := common.WithProperties(context.Background(), map[string]string{})
	newComposeYAML, ctx, err := a.prepareUpdate(ctx)
	if err != nil {
		end()
		return err
	}

	started := time.Now()
	updateChecks.Lock()
	before := updateChecks.byApp[a.Name].pulled
	updateChecks.byApp[a.Name] = updateCheck{pulled: before, view: codegen.UpdateCheck{
		State: updateCheckRunning, StartedAt: &started, Images: []codegen.UpdateCheckImage{}, UnchangedIds: []string{},
	}}
	updateChecks.Unlock()

	go func() {
		defer end()
		ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
		defer cancel()

		check := a.lookAtUpdate(ctx, newComposeYAML, before)
		finished := time.Now()
		check.view.StartedAt, check.view.FinishedAt = &started, &finished

		updateChecks.Lock()
		defer updateChecks.Unlock()
		updateChecks.byApp[a.Name] = check
	}()

	return nil
}

// lookAtUpdate is the check itself. before is the images an earlier one left.
func (a *ComposeApp) lookAtUpdate(ctx context.Context, newComposeYAML []byte, before []string) updateCheck {
	check := updateCheck{view: codegen.UpdateCheck{Images: []codegen.UpdateCheckImage{}, UnchangedIds: []string{}}}
	failed := func(err error) updateCheck {
		logger.Info("the update could not be checked", zap.Error(err), zap.String("name", a.Name))
		message := err.Error()
		check.view.State, check.view.Message = updateCheckFailed, &message
		return check
	}

	_, cli, err := applyDocker()
	if err != nil {
		return failed(err)
	}
	defer cli.Close()

	next, err := a.loadBeside(newComposeYAML)
	if err != nil {
		return failed(err)
	}

	candidates, unchanged, pulled, err := a.pullCandidates(ctx, cli, next)
	remove := func(ids []string) {
		for _, id := range ids {
			// never forced: Docker keeps an image a container or another tag holds
			_, _ = cli.ImageRemove(context.WithoutCancel(ctx), id, client.ImageRemoveOptions{})
		}
	}
	remove(slices.DeleteFunc(slices.Clone(before), func(id string) bool { return slices.Contains(pulled, id) }))
	if err != nil {
		remove(pulled)
		return failed(err)
	}

	check.view.UnchangedIds = unchanged
	helps := false
	for _, c := range candidates {
		for _, old := range c.olds {
			image := compareForCheck(ctx, c, old)
			helps = helps || len(image.FixedIds) > 0
			check.view.Images = append(check.view.Images, image)
		}
	}
	// kept when it fixes something: the update likely follows, and downloads nothing again
	if helps {
		check.pulled = pulled
	} else {
		remove(pulled)
	}
	check.view.State = updateCheckDone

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

// pullCandidates pulls the images of next, notes what would change, and points each tag back
// where it was. unchanged is the images the app runs that the update leaves as they are.
// pulled is what the pull brought in, returned on an error too.
func (a *ComposeApp) pullCandidates(ctx context.Context, cli imageTagger, next *ComposeApp) (candidates []candidateImage, unchanged, pulled []string, err error) {
	refs := []string{}
	for _, name := range pulledServiceNames(next.Services) {
		if ref := next.Services[name].Image; ref != "" && !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	// where each tag points now, not what the app runs: a check leaves the tags as it found them
	held := map[string]string{}
	for _, ref := range refs {
		if now, err := cli.ImageInspect(ctx, ref); err == nil {
			held[ref] = now.ID
		}
	}

	defer func() {
		ctx := context.WithoutCancel(ctx)
		for _, ref := range refs {
			if now, err := cli.ImageInspect(ctx, ref); err == nil && now.ID != held[ref] && !slices.Contains(pulled, now.ID) {
				pulled = append(pulled, now.ID)
			}
		}
		pointTagsBack(ctx, cli, a.Name, held)
	}()

	for _, ref := range refs {
		if err := pullForCheck(ctx, ref); err != nil {
			return nil, nil, nil, fmt.Errorf("%s could not be downloaded: %w", ref, err)
		}
		// candidateImages leaves out what it cannot inspect: here that would read as unchanged
		if _, err := cli.ImageInspect(ctx, ref); err != nil {
			return nil, nil, nil, err
		}
	}
	listed, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", api.ProjectLabel+"="+a.Name),
	})
	if err != nil {
		return nil, nil, nil, err
	}

	candidates = candidateImages(ctx, cli, a, next)
	changes := map[string]bool{}
	for _, c := range candidates {
		for _, old := range c.olds {
			changes[c.service+" "+old] = true
		}
	}
	unchanged = []string{}
	for _, c := range listed.Items {
		service := c.Labels[api.ServiceLabel]
		// a service the update drops is neither changed nor unchanged: nothing is said of it
		if _, stays := next.Services[service]; stays && !changes[service+" "+c.ImageID] && !slices.Contains(unchanged, c.ImageID) {
			unchanged = append(unchanged, c.ImageID)
		}
	}

	return candidates, unchanged, nil, nil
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
var pullForCheck = func(ctx context.Context, ref string) error {
	var failed error
	err := docker.PullImage(ctx, ref, func(out io.ReadCloser) { failed = pullError(out) })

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
