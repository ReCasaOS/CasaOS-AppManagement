package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/docker"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/samber/lo"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// How many registries to ask at once. Each answer is a token request followed by a
// HEAD, both mostly latency, so the limit is about not looking like a scraper to a
// registry rather than about local CPU.
const imageUpdateConcurrency = 8

// imageUpdates holds two different answers, and telling them apart matters.
//
// `registry` is what the registries said: this image is not the one on disk. That is
// an input to a decision, not the decision.
//
// `offered` is what the update button will actually do. For an app with a catalogue
// entry an update writes the CATALOGUE's compose, so a moved image the catalogue
// would not act on is not an update anyone can take -- and badging it produced
// exactly what a user reported: a badge saying an update was available beside a
// button answering `is up to date`. The dashboard reads this one.
//
// Both are filled by a check pass. The app grid renders on the dashboard's first
// paint and must never be the thing that waits on a registry, so it only ever reads.
//
// `moved` names, for an app the registries said moved, the services whose image did: what
// the plan of an update lists. It follows `registry`, set and dropped with it.
//
// `running` is, by app and service, what its containers were created from where that is not
// the compose file's image (startedFrom): what an update must not go behind.
var imageUpdates = struct {
	sync.RWMutex
	registry map[string]bool
	offered  map[string]bool
	moved    map[string][]string
	running  map[string]map[string][]string
}{registry: map[string]bool{}, offered: map[string]bool{}, moved: map[string][]string{}, running: map[string]map[string][]string{}}

// MovedServices is the services of an app whose published image moved at the last check,
// or nil when that is not known: nobody checked, or the answer came from an older version.
func MovedServices(appName string) []string {
	imageUpdates.RLock()
	defer imageUpdates.RUnlock()

	return imageUpdates.moved[appName]
}

// ImageUpdateAvailable reports whether an update is on offer for an app, or nil if
// nothing has looked since this service started. Nil is not "up to date": the
// dashboard shows a badge for true and nothing for either other case, and conflating
// them would claim an app is current when nobody has looked.
func ImageUpdateAvailable(appName string) *bool {
	imageUpdates.RLock()
	defer imageUpdates.RUnlock()

	updatable, ok := imageUpdates.offered[appName]
	if !ok {
		return nil
	}

	return &updatable
}

// imageUpdatable is the registry's half of the answer, folded to a plain yes or no
// for the decision that combines it with the catalogue. Unknown counts as no: nobody
// has looked, which is not a reason to offer an update.
func imageUpdatable(appName string) bool {
	imageUpdates.RLock()
	defer imageUpdates.RUnlock()

	return imageUpdates.registry[appName]
}

// startedFrom is, by service, the references its containers were created from where they are
// not the one the compose file names: another tool replaced the container and left the file
// alone.
// shortcut: the daemon lists an image that lost its tag by its ID, which names no version;
// inspect the container for its reference if a report shows one.
func startedFrom(composeApp *ComposeApp, containers map[string][]types.Container) map[string][]string {
	started := map[string][]string{}
	for name, service := range composeApp.Services {
		for _, c := range containers[name] {
			if c.Image != "" && c.Image != service.Image && !lo.Contains(started[name], c.Image) {
				started[name] = append(started[name], c.Image)
			}
		}
	}

	return started
}

// rememberRunning keeps what startedFrom found. Known before any registry is asked, so an
// app whose registry does not answer has it too.
func rememberRunning(appName string, started map[string][]string) {
	imageUpdates.Lock()
	defer imageUpdates.Unlock()

	if len(started) == 0 {
		delete(imageUpdates.running, appName)
		return
	}
	imageUpdates.running[appName] = started
}

func runningReferences(appName, service string) []string {
	imageUpdates.RLock()
	defer imageUpdates.RUnlock()

	return imageUpdates.running[appName][service]
}

// rememberOffered records what the update button would do for the apps it was asked
// about, leaving every other app's answer alone.
func rememberOffered(offered map[string]bool) {
	imageUpdates.Lock()
	defer imageUpdates.Unlock()

	for name, updatable := range offered {
		imageUpdates.offered[name] = updatable
	}
}

// CheckImageUpdates asks every installed app's registry what its tags point at now
// and compares that with the copy on disk.
//
// This is what sees an app that came from no app store. The store's upgradable list
// compares tags against a catalogue, so it is blind to an app nobody publishes a
// catalogue entry for, and equally blind to a tag that has been republished under
// the same name -- which is what `latest` does every time.
func CheckImageUpdates(ctx context.Context) (*codegen.ImageUpdateCheckResult, error) {
	composeApps, err := MyService.Compose().List(ctx)
	if err != nil {
		return nil, err
	}

	// What the apps are RUNNING, in one call per engine for every app at once.
	daemons := map[engine.Engine]dockerDaemon{}
	running := map[engine.Engine]map[string]map[string][]types.Container{}
	for _, e := range engine.All() {
		cli, err := e.Client()
		if err != nil {
			return nil, err
		}
		defer cli.Close()
		listing, cancel := ctx, context.CancelFunc(func() {})
		if e == engine.Podman {
			listing, cancel = context.WithTimeout(ctx, engine.ListTimeout)
		}
		containers, err := containersByService(listing, cli, "")
		cancel()
		if err != nil && e == engine.Docker {
			return nil, err
		}
		if err != nil {
			logger.Error("Podman's containers cannot be listed for the update check", zap.Error(err))
			continue
		}
		daemons[e], running[e] = cli, containers
	}

	// Apps whose update checks are off are not asked about (CasaOS#171): no registry
	// call, and no badge.
	checked := make(map[string]*ComposeApp, len(composeApps))
	off := map[string]bool{}
	for name, composeApp := range composeApps {
		if UpdateChecksOff.Has(name) { // shortcut: the file is read once per app, a handful of times every 6 hours
			off[name] = false
			continue
		}
		checked[name] = composeApp
	}

	// Several apps can run the same image, and a registry should be asked once for
	// it rather than once per app.
	digests := checkRegistries(ctx, distinctImages(checked))

	result := &codegen.ImageUpdateCheckResult{
		Updatable: []string{},
		Unchecked: map[string]string{},
	}

	fresh := make(map[string]bool, len(checked))
	freshMoved := make(map[string][]string, len(checked))
	for name, composeApp := range checked {
		if publishesNothing(composeApp) {
			continue
		}

		on := composeApp.engine()
		if daemons[on] == nil {
			result.Unchecked[name] = ErrPodmanMissing.Error()
			continue
		}
		rememberRunning(name, startedFrom(composeApp, running[on][name]))
		moved, reason := movedServices(ctx, daemons[on], composeApp, running[on][name], digests)
		if reason != "" {
			result.Unchecked[name] = reason
			continue
		}

		fresh[name] = len(moved) > 0
		freshMoved[name] = moved
	}

	remember(fresh, freshMoved, composeApps)

	// What the registries said is only half of it. An update writes the catalogue's
	// compose for an app that has an entry, so an image that moved somewhere the
	// catalogue will not follow is not an update anyone can take. Ask what the button
	// would do, and report and badge that.
	offered := make(map[string]bool, len(fresh))
	for name := range fresh {
		MyService.AppStoreManagement().ForgetUpgradable(name)

		if MyService.AppStoreManagement().IsUpdateAvailable(composeApps[name]) {
			offered[name] = true
			result.Updatable = append(result.Updatable, name)

			continue
		}

		offered[name] = false
	}
	sort.Strings(result.Updatable)

	// An app whose registry could not answer may still have changed under its badge, moved
	// to an image of the owner's own for one: ask the button again, over the registry answer
	// remember kept, so an unreachable registry alone changes nothing (CasaOS#297).
	for name := range result.Unchecked {
		if ImageUpdateAvailable(name) != nil {
			MyService.AppStoreManagement().ForgetUpgradable(name)
			offered[name] = MyService.AppStoreManagement().IsUpdateAvailable(composeApps[name])
		}
	}

	// turned off while this pass ran: its badge stays gone
	for _, name := range UpdateChecksOff.List() {
		delete(offered, name)
		off[name] = false
	}
	rememberOffered(offered)
	rememberOffered(off)
	saveImageUpdates()

	return result, nil
}

// SetUpdateChecks takes an app out of the update checks, or puts it back (CasaOS#171).
// Off, its badge goes at once; on, its answer is unknown until the next check.
func SetUpdateChecks(app string, off bool) error {
	if err := UpdateChecksOff.Set(app, off); err != nil {
		return err
	}

	MyService.AppStoreManagement().ForgetUpgradable(app)
	if off {
		rememberOffered(map[string]bool{app: false})
	} else {
		// what the registry said before the checks were turned off may be weeks old
		imageUpdates.Lock()
		delete(imageUpdates.offered, app)
		delete(imageUpdates.registry, app)
		delete(imageUpdates.moved, app)
		imageUpdates.Unlock()
	}
	saveImageUpdates()

	return nil
}

// CheckImageUpdatesForApp answers for one app and records it, leaving every other
// app's answer alone.
//
// This is what makes the per-app button honest. It is called `Check then update`,
// and for an app that came from no store there is nothing else to check: without
// this it would answer from whatever the last sweep happened to leave in the cache,
// or from nothing at all if no sweep has run.
func CheckImageUpdatesForApp(ctx context.Context, composeApp *ComposeApp) error {
	if UpdateChecksOff.Has(composeApp.Name) {
		return nil // nothing is asked for it (CasaOS#171); its answer says why
	}

	cli, err := composeApp.engine().Client()
	if err != nil {
		return err
	}
	defer cli.Close()

	containers, err := containersByService(ctx, cli, composeApp.Name)
	if err != nil {
		return err
	}

	rememberRunning(composeApp.Name, startedFrom(composeApp, containers[composeApp.Name]))
	only := map[string]*ComposeApp{composeApp.Name: composeApp}
	moved, reason := movedServices(ctx, cli, composeApp, containers[composeApp.Name], checkRegistries(ctx, distinctImages(only)))
	if reason == "" {
		// scoped, because asking what the button would do reads this same lock
		func() {
			imageUpdates.Lock()
			defer imageUpdates.Unlock()
			imageUpdates.registry[composeApp.Name] = len(moved) > 0
			imageUpdates.moved[composeApp.Name] = moved
		}()
	}

	MyService.AppStoreManagement().ForgetUpgradable(composeApp.Name)
	// Without an answer from the registry too: what runs may have changed under the badge, as
	// in the check of every app.
	if reason == "" || ImageUpdateAvailable(composeApp.Name) != nil {
		rememberOffered(map[string]bool{
			composeApp.Name: MyService.AppStoreManagement().IsUpdateAvailable(composeApp),
		})
	}
	saveImageUpdates()

	if reason != "" {
		return fmt.Errorf("%s: %s", composeApp.Name, reason)
	}

	return nil
}

// remember replaces the cache with this pass's answers, keeping the previous answer
// for an app this pass could not check, and dropping apps that are gone, or now built
// here (publishesNothing, CasaOS#297) -- from BOTH maps. An `offered` entry that outlives
// what it was about badges an app, or the next install under its name, while the button,
// asking the catalogue afresh, refuses to act: exactly the mismatch the registry/offered
// split exists to prevent. A restart used to clear it, and persisting the cache closed
// that last escape hatch.
func remember(fresh map[string]bool, moved map[string][]string, installed map[string]*ComposeApp) {
	imageUpdates.Lock()
	defer imageUpdates.Unlock()

	answerable := func(name string) bool {
		composeApp, stillInstalled := installed[name]
		return stillInstalled && !publishesNothing(composeApp)
	}

	next := make(map[string]bool, len(fresh))
	nextMoved := make(map[string][]string, len(fresh))
	for name, updatable := range fresh {
		next[name] = updatable
		nextMoved[name] = moved[name]
	}
	for name, updatable := range imageUpdates.registry {
		if !answerable(name) {
			continue
		}
		if _, answered := next[name]; !answered {
			next[name] = updatable
			nextMoved[name] = imageUpdates.moved[name]
		}
	}

	imageUpdates.registry, imageUpdates.moved = next, nextMoved

	for name := range imageUpdates.running {
		if !answerable(name) {
			delete(imageUpdates.running, name)
		}
	}
	for name := range imageUpdates.offered {
		if !answerable(name) {
			delete(imageUpdates.offered, name)
		}
	}
}

// settleImageUpdates is for a save of the app's settings. It pulled, so the registries
// hold nothing newer than what runs; what the catalogue offers was not applied, and is
// asked again. Forgetting both instead would hide an offer the save left standing.
func settleImageUpdates(composeApp *ComposeApp) {
	func() {
		imageUpdates.Lock()
		defer imageUpdates.Unlock()
		imageUpdates.registry[composeApp.Name] = false
		delete(imageUpdates.moved, composeApp.Name)
		delete(imageUpdates.running, composeApp.Name)
	}()

	MyService.AppStoreManagement().ForgetUpgradable(composeApp.Name)
	rememberOffered(map[string]bool{
		composeApp.Name: MyService.AppStoreManagement().IsUpdateAvailable(composeApp),
	})
	saveImageUpdates()
}

// forgetImageUpdates drops both of an app's answers, for the two moments when what is
// cached stopped being about the app in front of us: it was uninstalled, or it was
// just updated. Neither leaves an answer that is true, and a stale `offered` badges an
// app the button will then refuse to act on.
//
// Unknown, not false: nobody has looked since, and the next check says what is true.
func forgetImageUpdates(appName string) {
	imageUpdates.Lock()
	delete(imageUpdates.registry, appName)
	delete(imageUpdates.offered, appName)
	delete(imageUpdates.moved, appName)
	delete(imageUpdates.running, appName)
	imageUpdates.Unlock()

	saveImageUpdates()
}

// dockerDaemon is what the update check needs of the daemon: which containers an app
// has, and what image a reference resolves to. An interface, so the branches below
// are testable on a machine where no daemon can start.
type dockerDaemon interface {
	ContainerList(ctx context.Context, options container.ListOptions) ([]types.Container, error)
	ImageInspectWithRaw(ctx context.Context, imageID string) (types.ImageInspect, []byte, error)
}

// containersByService lists the containers of one compose project -- or of every
// project, for an empty name -- grouped by app and then by the service owning them.
//
// Not composeApp.Containers: compose's summaries carry the image NAME a container
// was created with, and the image ID is the one field this check exists to read. One
// list call also answers for every app at once, where Ps is a call per app.
func containersByService(ctx context.Context, cli dockerDaemon, project string) (map[string]map[string][]types.Container, error) {
	label := api.ProjectLabel
	if project != "" {
		label += "=" + project
	}

	// All, because a stopped app still has containers and the image they were created
	// from is the one that comes back when it starts. Asking only running ones would
	// send every paused app down the fallback path below.
	containers, err := cli.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", label)),
	})
	if err != nil {
		return nil, err
	}

	byApp := map[string]map[string][]types.Container{}
	for _, c := range containers {
		// a `compose run` leftover is not what the app runs
		if c.Labels[api.OneoffLabel] == "True" {
			continue
		}

		app, service := c.Labels[api.ProjectLabel], c.Labels[api.ServiceLabel]
		if app == "" || service == "" {
			continue
		}

		if byApp[app] == nil {
			byApp[app] = map[string][]types.Container{}
		}
		byApp[app][service] = append(byApp[app][service], c)
	}

	return byApp, nil
}

// localImage is what one image a service runs says of itself: its repo digests, and the
// manifest the daemon recorded its containers were created from (nil when it recorded none).
type localImage struct {
	repoDigests []string
	manifest    *ocispec.Descriptor
}

// runningDigests answers what the registry should be compared against for one
// service: the digests of the image each of its containers was CREATED FROM, one
// entry per distinct image. Replicas made from the same image collapse to one entry;
// replicas that disagree keep one each, because a stale one among them is still
// stale.
//
// The second return says the answer came from the tag on disk instead. That is a
// weaker and different question -- see the caller for why it is logged.
func runningDigests(ctx context.Context, cli dockerDaemon, containers []types.Container, image string) ([]localImage, bool) {
	digests := []localImage{}
	seen := map[string]struct{}{}

	for _, c := range containers {
		// replicas on one index can run two of its manifests (CasaOS#310): each is asked
		key := c.ImageID
		if m := c.ImageManifestDescriptor; m != nil {
			key += " " + m.Digest.String()
		}
		if _, ok := seen[key]; c.ImageID == "" || ok {
			continue
		}
		seen[key] = struct{}{}

		local, _, err := cli.ImageInspectWithRaw(ctx, c.ImageID)
		if err != nil {
			// re-tagged or pruned since this container started, so it cannot say what
			// it runs and does not get a vote
			logger.Info("cannot inspect the image a container was created from",
				zap.String("container", c.ID), zap.String("imageID", c.ImageID), zap.Error(err))
			continue
		}

		digests = append(digests, localImage{repoDigests: local.RepoDigests, manifest: c.ImageManifestDescriptor})
	}

	if len(digests) > 0 {
		return digests, false
	}

	local, _, err := cli.ImageInspectWithRaw(ctx, image)
	if err != nil {
		logger.Info("cannot inspect image, skipping", zap.String("image", image), zap.Error(err))
		return nil, true
	}

	return []localImage{{repoDigests: local.RepoDigests}}, true
}

// verdict folds an app's services into one answer, comparing what each registry
// publishes now against the image that service's containers were created from. An
// app is updatable as soon as one container is not on the published image -- every
// service of a compose app is recreated together, so one stale container is enough.
//
// A partial "yes" is still an answer: one image is known to have moved, and nothing
// unasked can take that back. A partial "no" is not. If any service could not be
// answered for, the app is unchecked and says which image and why -- an unreachable
// registry is not evidence that nothing changed, and a two-service stack where only
// the reachable half was compared must not report itself up to date.
func verdict(ctx context.Context, cli dockerDaemon, composeApp *ComposeApp, containers map[string][]types.Container, published map[string]registryDigest) (bool, string) {
	moved, reason := movedServices(ctx, cli, composeApp, containers, published)
	return len(moved) > 0, reason
}

// movedServices is verdict naming the services whose published image moved, so the plan of
// an update lists those and not every service of the app. Every service is asked: one that
// moved is still an answer when a later one cannot be checked.
func movedServices(ctx context.Context, cli dockerDaemon, composeApp *ComposeApp, containers map[string][]types.Container, published map[string]registryDigest) ([]string, string) {
	var firstReason string
	answered := false
	moved := []string{}

	// Without the digest. A compose file that pins one names the image as
	// `repo:tag@sha256:<64 hex>`, and putting that in a message a person reads buries
	// both the app and the cause under a line of hex. The full reference is in the
	// logs, where something is actually being debugged.
	reason := func(image, why string) {
		if firstReason == "" {
			if at := strings.Index(image, "@"); at > 0 {
				image = image[:at]
			}

			firstReason = fmt.Sprintf("%s: %s", image, why)
		}
	}

	// a service built on this box has no registry to fall behind (pulledServiceNames)
	for _, name := range pulledServiceNames(composeApp.Services) {
		image := composeApp.Services[name].Image
		if image == "" {
			continue
		}

		registry, ok := published[image]
		if !ok {
			reason(image, "nothing asked its registry")
			continue
		}
		if registry.reason != "" {
			reason(image, registry.reason)
			continue
		}
		if registry.notPublished {
			// in no registry, held on this box: a tag made here has nothing to update to, and it
			// does not stop the check of the app's other images (CasaOS#322). The reference itself
			// is asked: a container of the service may run what an earlier compose file named
			if _, _, err := cli.ImageInspectWithRaw(ctx, image); err == nil {
				answered = true
				continue
			}
			reason(image, "no registry publishes it, and this box does not hold it")
			continue
		}

		digests, fromDisk := runningDigests(ctx, cli, containers[name], image)
		if len(digests) == 0 {
			reason(image, "not pulled on this host")
			continue
		}

		if fromDisk {
			// Loud on purpose. This answers "is the copy on my disk the published
			// one", which is NOT the question: a pull that never got recreated -- a
			// failed update, or another tool on the host -- matches on disk while the
			// container keeps running the old image. It is the right answer only while
			// there is no container to ask, so it must not quietly become the usual path.
			logger.Warn("no container to read an image from, comparing the tag on disk instead",
				zap.String("app", composeApp.Name), zap.String("service", name), zap.String("image", image))
		}

		for _, local := range digests {
			// a pull that moved the tag left the index a container still runs with no name, so no
			// repo digest (CasaOS#310); the manifest the daemon recorded for it still answers
			m := local.manifest
			if len(local.repoDigests) == 0 && (m == nil || m.Platform == nil || m.Digest == "") {
				// built here, loaded from a tar, or pulled before the daemon recorded
				// digests: nothing published to compare against
				reason(image, "built locally, so there is no published digest to compare")
				continue
			}
			if docker.ContainsDigest(local.repoDigests, registry.digest) {
				answered = true
				continue
			}

			platformChanged, why := platformMoved(image, registry.digest, local.manifest)
			if why != "" {
				reason(image, why)
				continue
			}
			answered = true
			if platformChanged {
				moved = append(moved, name)
				break
			}
		}
	}

	if len(moved) > 0 {
		return moved, ""
	}
	if firstReason != "" {
		return nil, firstReason
	}
	if !answered {
		return nil, "none of its services runs an image a registry publishes"
	}

	return nil, ""
}

// publishesNothing is an app whose every service is built on this box, a git app or
// a compose file of build: sections. No registry publishes what it runs, so a check
// of the registries has nothing to say about it: its code comes from where it is
// built from. The check of every app leaves it out, as it leaves out the built
// services of an app that also pulls some (pulledServiceNames). Listed among the apps
// it could not check, it read as a failure on every run.
func publishesNothing(composeApp *ComposeApp) bool {
	return len(pulledServiceNames(composeApp.Services)) == 0
}

// registryDigest is what one registry answered for one image, or why it could not be
// asked. A reason rather than a guess: an unreachable registry is not evidence that
// nothing has changed, and reporting that as up to date is how a host silently stops
// being told about updates.
type registryDigest struct {
	digest string
	reason string
	// the registry answered that it has no such image (docker.ErrNotPublished): a tag made on
	// this box, a copy kept to go back to (CasaOS#322)
	notPublished bool
}

func distinctImages(composeApps map[string]*ComposeApp) []string {
	seen := map[string]struct{}{}
	images := []string{}

	for _, composeApp := range composeApps {
		for _, name := range pulledServiceNames(composeApp.Services) {
			image := composeApp.Services[name].Image
			if image == "" {
				continue
			}
			if _, ok := seen[image]; ok {
				continue
			}
			seen[image] = struct{}{}
			images = append(images, image)
		}
	}
	sort.Strings(images)

	return images
}

// checkRegistries asks each registry what its tag points at now.
func checkRegistries(ctx context.Context, images []string) map[string]registryDigest {
	answers := make(map[string]registryDigest, len(images))

	var mu sync.Mutex
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(imageUpdateConcurrency)

	for _, image := range images {
		image := image
		group.Go(func() error {
			answer := registryDigest{}

			if err := groupCtx.Err(); err != nil {
				answer.reason = "the check was cancelled before its registry was asked"
			} else if digest, err := docker.RegistryDigest(image); errors.Is(err, docker.ErrNotPublished) {
				logger.Info("no registry publishes the image", zap.String("image", image), zap.Error(err))
				answer.notPublished = true
			} else if err != nil {
				logger.Info("cannot reach registry for image, skipping", zap.String("image", image), zap.Error(err))
				answer.reason = "its registry could not be reached"
				var status *docker.RegistryStatusError
				if errors.As(err, &status) {
					answer.reason = "its registry answered " + status.Status
				}
			} else {
				answer.digest = digest
			}

			mu.Lock()
			defer mu.Unlock()
			answers[image] = answer

			// One unreachable registry must not abandon the other images, so a
			// failure is recorded rather than returned.
			return nil
		})
	}
	_ = group.Wait()

	return answers
}

// Where the answers live between runs. The dashboard badges an app from this cache,
// so without it every restart blanks the badges until a sweep has run again -- and
// with a check interval measured in hours, that is most of the time.
//
// A var, not a const, only so a test can point it somewhere writable.
var imageUpdateStatePath = "/var/lib/casaos/image_updates.json"

// persistedImageUpdates keeps the two maps apart on disk for the same reason they
// are apart in memory: what the registries said is not what the update button will
// do, and seeding one from the other is how an app gets badged that the button then
// refuses to act on.
type persistedImageUpdates struct {
	Registry map[string]bool     `json:"registry"`
	Offered  map[string]bool     `json:"offered"`
	Moved    map[string][]string `json:"moved,omitempty"`

	Running map[string]map[string][]string `json:"running,omitempty"`
}

// LoadImageUpdates restores what the last run found, so the dashboard's first paint
// after a restart shows the badges it showed before it.
func LoadImageUpdates() {
	buf, err := os.ReadFile(imageUpdateStatePath)
	if err != nil {
		if !os.IsNotExist(err) {
			logger.Error("cannot read remembered image update answers", zap.String("path", imageUpdateStatePath), zap.Error(err))
		}
		return
	}

	var state persistedImageUpdates
	if err := json.Unmarshal(buf, &state); err != nil {
		logger.Error("remembered image update answers are unreadable, starting with none", zap.String("path", imageUpdateStatePath), zap.Error(err))
		return
	}

	imageUpdates.Lock()
	defer imageUpdates.Unlock()

	if state.Registry != nil {
		imageUpdates.registry = state.Registry
	}
	if state.Offered != nil {
		imageUpdates.offered = state.Offered
	}
	if state.Moved != nil {
		imageUpdates.moved = state.Moved
	}
	if state.Running != nil {
		imageUpdates.running = state.Running
	}
}

// saveImageUpdates writes the answers where the next run will find them.
//
// Through a temporary file, an fsync and a rename, because the file being replaced is
// one the next start reads: a write cut short by a power loss on a home server would
// leave a truncated file where a readable one was, and the badges would come back
// wrong rather than merely absent. The sync is what makes that true -- a rename
// ordered before the data reaches the disk publishes the same truncated file.
//
// The temporary file gets a name of its own. The six-hourly sweep and someone
// pressing `Check then update` can finish at once, and a fixed temp name has both
// writing the same file: one renames it while the other is still writing, the next
// start cannot parse what lands, and every badge disappears -- which is what the
// rename was there to prevent.
func saveImageUpdates() {
	imageUpdates.RLock()
	buf, err := json.Marshal(persistedImageUpdates{
		Registry: imageUpdates.registry,
		Offered:  imageUpdates.offered,
		Moved:    imageUpdates.moved,
		Running:  imageUpdates.running,
	})
	imageUpdates.RUnlock()

	if err != nil {
		logger.Error("cannot encode image update answers", zap.Error(err))
		return
	}

	if err := os.MkdirAll(filepath.Dir(imageUpdateStatePath), 0o755); err != nil {
		logger.Error("cannot create the directory for image update answers", zap.String("path", imageUpdateStatePath), zap.Error(err))
		return
	}

	tmp, err := os.CreateTemp(filepath.Dir(imageUpdateStatePath), filepath.Base(imageUpdateStatePath)+".*.tmp")
	if err != nil {
		logger.Error("cannot create a file for image update answers", zap.String("path", imageUpdateStatePath), zap.Error(err))
		return
	}
	tmpPath := tmp.Name()

	// every path out of the write below leaves nothing behind: a full disk that leaks
	// a temp file per attempt fills what is left of it
	if err := writeAndSync(tmp, buf); err != nil {
		logger.Error("cannot write image update answers", zap.String("path", tmpPath), zap.Error(err))
	} else if err := os.Rename(tmpPath, imageUpdateStatePath); err != nil {
		logger.Error("cannot store image update answers", zap.String("path", imageUpdateStatePath), zap.Error(err))
	} else {
		return
	}

	if err := os.Remove(tmpPath); err != nil {
		logger.Error("cannot remove the leftover image update answers", zap.String("path", tmpPath), zap.Error(err))
	}
}

// writeAndSync fills a file and puts it on the disk, closing it either way. 0o644
// because os.CreateTemp makes it private and this replaces a file that was readable.
func writeAndSync(f *os.File, buf []byte) error {
	defer f.Close()

	if err := f.Chmod(0o644); err != nil {
		return err
	}
	if _, err := f.Write(buf); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}

	return f.Close()
}
