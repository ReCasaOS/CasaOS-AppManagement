package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/distribution/reference"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// The owner's "go back to the version before": the copy taken before the last update puts the
// app back as it was, data, compose file, .env and images. The copy is kept: going back twice
// uses it again.

var ErrNoCopyBeforeUpdate = errors.New("there is no copy of the app from before its update")

// ErrImageHeldByOtherApp refuses a go-back whose tag cannot go back: another app runs the
// image it points at now, and the old data would start on that new image. The API answers 409.
type ErrImageHeldByOtherApp struct {
	Image string
	Apps  []string
}

func (e ErrImageHeldByOtherApp) Error() string {
	return fmt.Sprintf("%s is also run by %s: stop or update it first", e.Image, strings.Join(e.Apps, ", "))
}

// claimCopyBeforeUpdate holds the app for a go-back and reads its copy. end releases the app.
func (a *ComposeApp) claimCopyBeforeUpdate() (end func(), m *BeforeUpdateManifest, err error) {
	end, err = Begin(a.Name, "restore")
	if err != nil {
		return nil, nil, err
	}
	// a backup copying the running app, or the box's restore, only marks it
	if kind := markedAs(a.Name, "backup", "restore"); kind != "" {
		end()
		return nil, nil, ErrAppBusy{App: a.Name, Running: kind}
	}
	if m, err = readCheckedBeforeUpdateCopy(a.Name); err == nil && m == nil {
		err = ErrNoCopyBeforeUpdate
	}
	if err != nil {
		end()
		return nil, nil, err
	}

	return end, m, nil
}

// RestoreBeforeUpdate goes back to the version before the last update, waited for.
func (a *ComposeApp) RestoreBeforeUpdate(ctx context.Context) error {
	end, m, err := a.claimCopyBeforeUpdate()
	if err != nil {
		return err
	}
	defer end()

	return a.goBackBeforeUpdate(ctx, m)
}

// StartRestoreBeforeUpdate is RestoreBeforeUpdate in the background: it answers once the app is
// held and its copy found (ErrAppBusy, ErrNoCopyBeforeUpdate); a failure after that is in the
// app's journal.
func (a *ComposeApp) StartRestoreBeforeUpdate(ctx context.Context) error {
	end, m, err := a.claimCopyBeforeUpdate()
	if err != nil {
		return err
	}
	// what refuses before anything is stopped is told now, not in the journal
	if err := a.checkGoBack(ctx, m); err != nil {
		end()
		return err
	}
	go func() {
		defer end()
		if err := a.goBackBeforeUpdate(ctx, m); err != nil {
			logger.Error("failed to go back to the version before the update", zap.Error(err), zap.String("app", a.Name))
			RecordAppEvent(a.Name, "went-back-before-update-failed", m.To, m.From, err.Error())
		}
	}()

	return nil
}

// goBackBeforeUpdate stops the app, puts the copy back, points the tags at the images it held
// and starts the old version. Never cut short: an app half put back is worse than none.
func (a *ComposeApp) goBackBeforeUpdate(ctx context.Context, m *BeforeUpdateManifest) error {
	ctx = context.WithoutCancel(ctx)
	// the app as it is now that it is held: the one the caller loaded may be stale
	a, err := LoadComposeAppFromConfigFile(a.Name, strings.Join(a.ComposeFiles, ","))
	if err != nil {
		return err
	}
	service, cli, err := applyDocker(a.engine())
	if err != nil {
		return err
	}
	defer cli.Close()

	if err := checkGoBackWith(ctx, cli, a, m); err != nil {
		return err
	}

	// read before the tags go back: the image the app runs now is the one the owner leaves
	running := serviceImagesRunBy(ctx, cli, a)
	main := mainService(a)
	// the ref the app runs now: the copy's To is stale when a later update took no copy
	left := mainImage(a)
	if left == "" {
		left = m.To
	}
	leftFrom := ""
	if id := running[main]; left != "" && id != m.Images[main] {
		leftFrom = rolledBackRef(ctx, cli, left, id)
	}

	// a power cut from here runs the put back again; the note goes once the go-back ends either way
	a.noteInterrupted(interruptedNote{Phase: notePhasePutBack, Stamp: m.Stamp, GoBack: true, LeftFrom: leftFrom})
	defer forgetInterruptedNote(a.Name)
	if err := service.Stop(ctx, a.Name, api.StopOptions{}); err != nil {
		err = fmt.Errorf("the app would not stop to go back to the version before its update: %w", err)
		// a stop that failed part-way may have put containers down
		if upErr := a.up(ctx, service, false); upErr != nil {
			err = errors.Join(err, upErr)
		}
		return err
	}
	if err := putBeforeUpdateDataBack(ctx, a, *m); err != nil {
		if errors.Is(err, errNothingPutBack) {
			if upErr := a.up(ctx, service, false); upErr != nil {
				err = errors.Join(err, upErr)
			}
			return err
		}
		return fmt.Errorf("the app is left stopped, its data only partly put back from the copy, which is kept: %w", err)
	}

	old, err := LoadComposeAppFromConfigFile(a.Name, strings.Join(a.ComposeFiles, ","))
	if err != nil {
		return fmt.Errorf("the app's data and compose file are back, but the compose file does not load: %w", err)
	}
	pointTagsBack(ctx, cli, a.Name, imagesByTag(old, m.Images))

	// what the night must not bring back, once the old files and images are in place
	if leftFrom != "" {
		setRolledBackFrom(a.Name, leftFrom)
	}

	// with RemoveOrphans: the new version may have added a service
	if err := old.up(ctx, service, true); err != nil {
		return fmt.Errorf("the app is back as it was before its update but did not start: %w", err)
	}
	RecordAppEvent(a.Name, "went-back-before-update", m.To, m.From, "")

	return nil
}

// checkGoBack is checkGoBackWith on a client of its own.
func (a *ComposeApp) checkGoBack(ctx context.Context, m *BeforeUpdateManifest) error {
	_, cli, err := applyDocker(a.engine())
	if err != nil {
		return err
	}
	defer cli.Close()

	return checkGoBackWith(ctx, cli, a, m)
}

// checkGoBackWith refuses, before anything is stopped, a go-back that would start the old data
// on a new image: an image the copy held is gone, or a tag cannot be pointed back at it because
// another app runs the image it points at now (pointTagsBack would leave it there).
func checkGoBackWith(ctx context.Context, cli imageTagger, a *ComposeApp, m *BeforeUpdateManifest) error {
	for name, id := range m.Images {
		if _, err := cli.ImageInspect(ctx, id); err != nil {
			return fmt.Errorf("the image %s of %s ran before its update is no longer on this box, so it was not touched: %w", id, name, err)
		}
	}

	// the tags the old compose file names, as the copy saved it and its read checked it
	old := a
	if len(m.Files) > 0 {
		// shortcut: the first compose file only, uninterpolated; an override naming images is read from the app now
		if text, ok := m.saved[m.Files[0].Copy]; ok {
			if parsed, err := NewComposeAppFromYAML(text, true, true); err == nil {
				old = parsed
			}
		}
	}
	for ref, id := range imagesByTag(old, m.Images) {
		now, err := cli.ImageInspect(ctx, ref)
		if err != nil || now.ID == id {
			continue
		}
		others, err := otherAppsRunning(ctx, cli, a.Name, now.ID)
		if err != nil {
			return fmt.Errorf("whether another app runs %s cannot be told, so the app was not touched: %w", ref, err)
		}
		if len(others) > 0 {
			return ErrImageHeldByOtherApp{Image: ref, Apps: others}
		}
	}

	return nil
}

// otherAppsRunning names the apps other than app whose containers run image; a container of no
// app is named by itself.
func otherAppsRunning(ctx context.Context, cli imageTagger, app, image string) ([]string, error) {
	listed, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return nil, err
	}
	others := []string{}
	for _, c := range listed.Items {
		if c.ImageID != image {
			continue
		}
		name := c.Labels[api.ProjectLabel]
		if name == "" && len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		if name != app && !slices.Contains(others, name) {
			others = append(others, name)
		}
	}

	return others, nil
}

// rolledBackRef is what the night compares an update with (rolledBackStill): ref pinned to the
// digest the registry published the image as, ref alone when it has none. A ref pinned by
// digest already says it.
func rolledBackRef(ctx context.Context, cli imageTagger, ref, id string) string {
	if strings.Contains(ref, "@") {
		return ref
	}
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ref
	}
	// the image the app ran, else the one its tag still points at
	for _, image := range []string{id, ref} {
		inspected, err := cli.ImageInspect(ctx, image)
		if err != nil {
			continue
		}
		// read as the night reads it (docker.ContainsDigest): whatever follows the "@"
		for _, rd := range inspected.RepoDigests {
			name, digest, found := strings.Cut(rd, "@")
			if d, err := reference.ParseNormalizedNamed(name); found && err == nil && d.Name() == named.Name() {
				return ref + "@" + digest
			}
		}
	}

	return ref
}

func setRolledBackFrom(app, from string) {
	autoUpdateLock.Lock()
	defer autoUpdateLock.Unlock()

	state, err := readAutoUpdate()
	if err == nil {
		state.RolledBackFrom[app] = from
		err = writeAutoUpdate(state)
	}
	if err != nil {
		logger.Error("the night may update again an app its owner went back from", zap.Error(err), zap.String("app", app))
	}
}

// dropCopyBehind drops the copy an earlier update left, and its tags. A git app has none.
func (a *ComposeApp) dropCopyBehind(ctx context.Context) {
	if m, _ := readBeforeUpdateCopy(a.Name); m == nil {
		return
	}
	if _, err := loadGitApp(a.Name); !errors.Is(err, ErrGitAppNotFound) {
		return
	}
	_, cli, err := applyDocker(a.engine())
	if err != nil {
		logger.Error("the copy of an earlier update is kept: no Docker client", zap.Error(err), zap.String("app", a.Name))
		return
	}
	defer cli.Close()
	if err := dropBeforeUpdateCopy(ctx, cli, a.Name); err != nil {
		logger.Error("failed to remove the copy of an earlier update", zap.Error(err), zap.String("app", a.Name))
	}
}

// forgetBeforeUpdate is what an uninstall drops: the copy and its tags, the owner's "without a
// copy", and what the night kept of the app's go-back and lack of room.
func forgetBeforeUpdate(ctx context.Context, cli imageTagger, app string) {
	forgetInterruptedNote(app)
	if err := dropBeforeUpdateCopy(ctx, cli, app); err != nil {
		logger.Error("failed to remove the copy of an uninstalled app", zap.Error(err), zap.String("app", app))
	}
	if err := UpdateWithoutCopy.Set(app, false); err != nil {
		logger.Error("failed to forget an uninstalled app's update without a copy", zap.Error(err), zap.String("app", app))
	}

	autoUpdateLock.Lock()
	defer autoUpdateLock.Unlock()
	state, err := readAutoUpdate()
	if err != nil {
		return
	}
	if _, ok := state.RolledBackFrom[app]; !ok && !state.NoRoom[app] {
		return
	}
	delete(state.RolledBackFrom, app)
	delete(state.NoRoom, app)
	if err := writeAutoUpdate(state); err != nil {
		logger.Error("failed to forget an uninstalled app's update state", zap.Error(err), zap.String("app", app))
	}
}

// CleanBeforeUpdateCopies, once at start and before any update can: the copies a stopped
// update left or an app removed since, and the image tags no complete copy holds.
func CleanBeforeUpdateCopies(ctx context.Context) {
	stacks, err := ListComposeStacks(ctx)
	// shortcut: a Docker that lists no app at all is taken for one not ready, nothing is swept
	if err != nil || len(stacks) == 0 {
		logger.Info("the copies before an update are not swept: Docker lists no app", zap.Error(err))
		return
	}
	installed := make([]string, 0, len(stacks))
	for _, s := range stacks {
		installed = append(installed, s.ID)
	}
	// an app Docker does not list but whose folder is still there is not gone: its copy stays
	if names, err := listBeforeUpdateCopies(); err == nil {
		for _, name := range names {
			// a copy left in the middle of its swap is the app's too
			name = strings.TrimSuffix(strings.TrimSuffix(name, ".new"), ".old")
			if !strings.Contains(name, ".") && !appRemoved(name) {
				installed = append(installed, name)
			}
		}
	}
	// a folder that cannot be listed says nothing of which copies are there: no tag is released
	if !sweepBeforeUpdateCopies(installed) {
		return
	}

	_, cli, err := applyDocker(engine.Docker)
	if err != nil {
		return
	}
	defer cli.Close()
	releaseOrphanBeforeUpdateImages(ctx, cli, installed)
}

// listBeforeUpdateCopies names what the copies' folder holds, opened without following a link.
func listBeforeUpdateCopies() ([]string, error) {
	root, err := openDirNoLink(BeforeUpdateRoot, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(root)

	return folderNames(root)
}

// releaseOrphanBeforeUpdateImages removes the tags of every app's repository that no complete
// copy of an installed app holds. Never forced: an image a container or another tag uses stays.
func releaseOrphanBeforeUpdateImages(ctx context.Context, cli imageTagger, installed []string) {
	held := map[string]bool{}   // "<repo>:" + "-<stamp>"
	needed := map[string]bool{} // "<repo>:" + the ID of an image a copy holds
	for _, app := range installed {
		if m, _ := readBeforeUpdateCopy(app); m != nil {
			held[beforeUpdateRepo(app)+":"+"-"+notInATag.ReplaceAllString(m.Stamp, "-")] = true
			for _, id := range m.Images {
				needed[beforeUpdateRepo(app)+":"+id] = true
			}
		}
	}
	holds := func(tag string) bool {
		repo, name, ok := strings.Cut(tag, ":")
		i := strings.LastIndex(name, "-")
		return ok && i >= 0 && held[repo+":"+name[i:]]
	}

	listed, err := cli.ImageList(ctx, client.ImageListOptions{Filters: make(client.Filters).Add("reference", beforeUpdateRepoRoot+"*")})
	if err != nil {
		logger.Error("failed to list the image tags of the copies before an update", zap.Error(err))
		return
	}
	for _, img := range listed.Items {
		for _, tag := range img.RepoTags {
			repo, _, ok := strings.Cut(tag, ":")
			if !ok || !strings.HasPrefix(repo, beforeUpdateRepoRoot) || holds(tag) {
				continue
			}
			// an image a copy needs keeps its older names until one of the copy's names it:
			// holding the copy's images may have failed
			if needed[repo+":"+img.ID] && !slices.ContainsFunc(img.RepoTags, func(t string) bool {
				return strings.HasPrefix(t, repo+":") && holds(t)
			}) {
				continue
			}
			if _, err := cli.ImageRemove(ctx, tag, client.ImageRemoveOptions{}); err != nil {
				logger.Info("an image tag no copy holds stays", zap.Error(err), zap.String("tag", tag))
			}
		}
	}
}

// BeforeUpdateCopy is the app's complete copy from before its last update, nil when none.
func BeforeUpdateCopy(app string) (*BeforeUpdateManifest, error) {
	return readBeforeUpdateCopy(app)
}

// BeforeUpdateRoomFor says whether the copy the app's next update takes fits, its size, and
// the room of its disk, or why that cannot be told.
func BeforeUpdateRoomFor(ctx context.Context, app *ComposeApp) codegen.BeforeUpdateRoom {
	return beforeUpdateRoomFor(ctx, app)
}

// DropBeforeUpdateCopy removes the app's copy and the tags that hold its images; never while
// an update or a go-back uses it (ErrAppBusy).
func DropBeforeUpdateCopy(ctx context.Context, app string) error {
	end, err := Begin(app, "drop copy")
	if err != nil {
		return err
	}
	defer end()
	_, cli, err := applyDocker(EngineOf(app))
	if err != nil {
		return err
	}
	defer cli.Close()

	return dropBeforeUpdateCopy(ctx, cli, app)
}
