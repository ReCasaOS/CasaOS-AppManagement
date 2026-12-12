package service

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
	"go.uber.org/zap"
)

// What a failed update puts back besides the files.
//
// An update that keeps a tag, `nginx:latest` pulled again for a newer build, moves the
// tag to the new image. Putting the old compose file back then starts the app on the new
// image all the same: the file names the tag, and the tag has moved. So the image each
// service of the app runs is noted before the pull, and a failed update points the tags
// back at them.

// imageTagger is what this needs of the daemon. An interface, so a test can read back
// what was tagged.
type imageTagger interface {
	ContainerList(ctx context.Context, options client.ContainerListOptions) (client.ContainerListResult, error)
	ImageInspect(ctx context.Context, imageID string, inspectOpts ...client.ImageInspectOption) (client.ImageInspectResult, error)
	ImageTag(ctx context.Context, options client.ImageTagOptions) (client.ImageTagResult, error)
	ImageRemove(ctx context.Context, imageID string, options client.ImageRemoveOptions) (client.ImageRemoveResult, error)
	ImageList(ctx context.Context, options client.ImageListOptions) (client.ImageListResult, error)
}

// imagesRunBy is, for each tag the app names, the image its containers run: not where the
// tag points, which another app's update may have moved already. A service with no
// container falls back on where the tag points. A reference pinned by digest is left
// out: a digest does not move. So is one the daemon does not hold.
func imagesRunBy(ctx context.Context, cli imageTagger, app *ComposeApp) map[string]string {
	return imagesByTag(app, serviceImagesRunBy(ctx, cli, app))
}

// imagesByTag is imagesRunBy from what serviceImagesRunBy found.
func imagesByTag(app *ComposeApp, byService map[string]string) map[string]string {
	held := map[string]string{}
	for name, id := range byService {
		if ref := app.Services[name].Image; !strings.Contains(ref, "@") {
			held[ref] = id
		}
	}

	return held
}

// serviceImagesRunBy is imagesRunBy by service: the image ID each service of the app runs,
// or the one its tag points at when it has no container.
func serviceImagesRunBy(ctx context.Context, cli imageTagger, app *ComposeApp) map[string]string {
	running := map[string]string{}
	if listed, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", api.ProjectLabel+"="+app.Name),
	}); err == nil {
		for _, c := range listed.Items {
			if service := c.Labels[api.ServiceLabel]; service != "" && c.ImageID != "" {
				running[service] = c.ImageID
			}
		}
	}

	images := map[string]string{}
	for name, service := range app.Services {
		ref := service.Image
		if ref == "" {
			continue
		}
		if id := running[name]; id != "" {
			images[name] = id
			continue
		}
		if inspected, err := cli.ImageInspect(ctx, ref); err == nil && inspected.ID != "" {
			images[name] = inspected.ID
		}
	}

	return images
}

// pointTagsBack makes each tag point at the image the app ran before the update. A tag
// that did not move is left alone, and so is one whose image another app's container
// runs now: pointing it back would take that app back a version at its next start. A
// failure is logged: the rest of the rollback goes on.
func pointTagsBack(ctx context.Context, cli imageTagger, app string, held map[string]string) {
	for ref, id := range held {
		now, err := cli.ImageInspect(ctx, ref)
		if err == nil && now.ID == id {
			continue
		}
		if err == nil && usedByAnotherApp(ctx, cli, app, now.ID) {
			logger.Info("a tag is left on the new image: another app runs it", zap.String("tag", ref), zap.String("app", app))
			continue
		}
		if _, err := cli.ImageTag(ctx, client.ImageTagOptions{Source: id, Target: ref}); err != nil {
			logger.Error("failed to point a tag back at the image the app ran", zap.Error(err), zap.String("tag", ref), zap.String("image", id))
		}
	}
}

// pulledSince is the images the app's tags point at now that they did not before: what a pull
// brought in. Read before pointTagsBack.
func pulledSince(ctx context.Context, cli imageTagger, held map[string]string) []string {
	pulled := []string{}
	for ref, id := range held {
		if now, err := cli.ImageInspect(ctx, ref); err == nil && now.ID != "" && now.ID != id {
			pulled = append(pulled, now.ID)
		}
	}

	return pulled
}

// usedByAnotherApp: a container of another compose project, or of none, runs the image.
// A daemon that cannot list its containers counts as yes: the tag is then left alone.
func usedByAnotherApp(ctx context.Context, cli imageTagger, app, image string) bool {
	listed, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return true
	}
	for _, c := range listed.Items {
		if c.ImageID == image && c.Labels[api.ProjectLabel] != app {
			return true
		}
	}

	return false
}

// beforeUpdateRepoRoot starts the repository of every tag that keeps an image the app ran
// before an update: one repository per app, "<root><app>", and a tag "<service>-<stamp>".
const beforeUpdateRepoRoot = "recasaos-before-update/"

var (
	validRepoName  = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*$`)
	notInARepoName = regexp.MustCompile(`[^a-z0-9]+`)
	notInATag      = regexp.MustCompile(`[^A-Za-z0-9_.-]`)
)

// beforeUpdateRepo is the repository of an app's held images. A compose project name
// already fits; anything else is lowercased and its other characters become "-" (two
// names can then share a repository, the stamp still tells the copies apart).
func beforeUpdateRepo(app string) string {
	if validRepoName.MatchString(app) {
		return beforeUpdateRepoRoot + app
	}
	name := strings.Trim(notInARepoName.ReplaceAllString(strings.ToLower(app), "-"), "-")
	if name == "" {
		name = "app"
	}

	return beforeUpdateRepoRoot + name
}

// holdBeforeUpdateImages gives each image the app ran before the update a tag of its own,
// so that pulling the new image, or pruning, cannot delete it while a copy exists.
// held maps a SERVICE name to an image ID; stamp is the copy's (BeforeUpdateManifest.Stamp).
func holdBeforeUpdateImages(ctx context.Context, cli imageTagger, app string, held map[string]string, stamp string) error {
	stamp = notInATag.ReplaceAllString(stamp, "-")

	var errs []error
	for service, id := range held {
		service = notInATag.ReplaceAllString(service, "-")
		if service == "" || service[0] == '.' || service[0] == '-' { // a tag cannot start with those
			service = "_" + service
		}
		if room := max(128-len(stamp)-1, 1); len(service) > room { // a tag is 128 characters at most
			service = service[:room]
		}

		target := beforeUpdateRepo(app) + ":" + service + "-" + stamp
		if _, err := cli.ImageTag(ctx, client.ImageTagOptions{Source: id, Target: target}); err != nil {
			errs = append(errs, fmt.Errorf("tag %s: %w", target, err))
		}
	}

	return errors.Join(errs...)
}

// releaseBeforeUpdateImages removes the tags that hold the images of one copy: those of
// the app's repository that end with its stamp. Only the tag goes: an image a container
// still uses, or another tag still names, stays.
func releaseBeforeUpdateImages(ctx context.Context, cli imageTagger, app, stamp string) error {
	suffix := "-" + notInATag.ReplaceAllString(stamp, "-")
	return releaseBeforeUpdateTags(ctx, cli, app, func(tag string, _ image.Summary) bool { return strings.HasSuffix(tag, suffix) })
}

// beforeUpdateTagsMu keeps apps whose names give the same repository (beforeUpdateRepo) from
// removing each other's copy tags: a release reads which copies are kept, then removes the rest,
// while no copy is swapped in or put back. A copy is tagged only once swapped in.
var beforeUpdateTagsMu sync.Mutex

// releaseStaleBeforeUpdateImages removes every tag of the app's repository that holds the
// images of no copy kept: the previous copy's, and any a release could not take before -- Docker
// keeps the last name of an image a container uses (CasaOS#310). The kept copies are those of
// every app whose name gives the same repository. Copies that cannot be listed: only the
// previous copy's tags go, as before.
func releaseStaleBeforeUpdateImages(ctx context.Context, cli imageTagger, app, previous string) error {
	beforeUpdateTagsMu.Lock()
	defer beforeUpdateTagsMu.Unlock()
	kept, needed, err := keptCopies(app)
	if err != nil {
		if previous == "" {
			return err
		}
		return errors.Join(err, releaseBeforeUpdateImages(ctx, cli, app, previous))
	}
	keeps := func(tag string) bool {
		for stamp := range kept {
			if strings.HasSuffix(tag, "-"+notInATag.ReplaceAllString(stamp, "-")) {
				return true
			}
		}
		return false
	}
	repo := beforeUpdateRepo(app) + ":"

	return releaseBeforeUpdateTags(ctx, cli, app, func(tag string, img image.Summary) bool {
		if keeps(tag) {
			return false
		}
		// an image a kept copy needs keeps its older names until one of that copy's names it:
		// holding the copy's images may have failed
		return !needed[img.ID] || slices.ContainsFunc(img.RepoTags, func(t string) bool {
			return strings.HasPrefix(t, repo) && keeps(t)
		})
	})
}

// releaseBeforeUpdateTags removes the tags of the app's repository that release says, never
// forced: Docker then keeps an image a container uses (running or stopped) or another tag names.
func releaseBeforeUpdateTags(ctx context.Context, cli imageTagger, app string, release func(tag string, img image.Summary) bool) error {
	repo := beforeUpdateRepo(app) + ":"
	listed, err := cli.ImageList(ctx, client.ImageListOptions{Filters: make(client.Filters).Add("reference", repo+"*")})
	if err != nil {
		return err
	}

	var errs []error
	for _, img := range listed.Items {
		for _, tag := range img.RepoTags {
			if !strings.HasPrefix(tag, repo) || !release(tag, img) {
				continue
			}
			if _, err := cli.ImageRemove(ctx, tag, client.ImageRemoveOptions{}); err != nil {
				errs = append(errs, fmt.Errorf("untag %s: %w", tag, err))
			}
		}
	}

	return errors.Join(errs...)
}
