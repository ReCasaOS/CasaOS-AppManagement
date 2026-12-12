package service

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/docker"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/containerd/platforms"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/pkg/compose"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"go.uber.org/zap"
)

// Whether an image moved is asked of the manifest for the box's platform, not of the index a tag
// names (CasaOS#310). A publisher that pushes an index again for one platform changes its digest
// for every other platform too, while their images stay what they were: docker compose then
// recreates nothing, and an update offered for it only stopped the app and started it again.

// platformManifestOf is what a registry publishes for one platform under a digest. A variable
// so a test asks no registry.
var platformManifestOf = docker.PlatformManifest

// platformMoved says whether published, the digest a registry gives an image's tag now, names
// another image than manifest, the one a container was created from, for that container's
// platform. A container the daemon recorded no manifest for (an older engine, the legacy image
// store) has only the index to go by: another index is an update, as it always was. why is set
// when the registry cannot say what it publishes for the platform: neither an update nor none.
func platformMoved(image, published string, manifest *ocispec.Descriptor) (moved bool, why string) {
	if manifest == nil || manifest.Platform == nil || manifest.Digest == "" {
		return true, ""
	}

	digest, err := platformManifestOf(image, published, *manifest.Platform)
	if err != nil {
		logger.Info("cannot read what the registry publishes for the container's platform",
			zap.String("image", image), zap.String("digest", published), zap.Error(err))
		return false, "its registry did not say what it publishes for " + platforms.Format(*manifest.Platform)
	}

	return digest != manifest.Digest.String(), ""
}

// samePlatformImage says two digests a registry gave for image name the same manifest for
// platform, the one the service's image is pulled for. Any doubt, a platform that cannot be told
// included, says no: they are then two images, as their digests say.
func samePlatformImage(image, a, b string, platform *ocispec.Platform) bool {
	if a == b {
		return true
	}
	if platform == nil {
		return false
	}

	pa, err := platformManifestOf(image, a, *platform)
	if err != nil {
		return false
	}
	pb, err := platformManifestOf(image, b, *platform)

	return err == nil && pa == pb
}

// publishedStill says the registry still publishes, under published, the image one of
// repoDigests names, for platform.
func publishedStill(image string, repoDigests []string, published string, platform *ocispec.Platform) bool {
	for _, rd := range repoDigests {
		if _, digest, found := strings.Cut(rd, "@"); found && samePlatformImage(image, digest, published, platform) {
			return true
		}
	}

	return false
}

// servicePlatform is the platform a service of an installed app is pulled for (pulledPlatform).
// nil when the app cannot be read. A variable so a test reads no app.
var servicePlatform = func(ctx context.Context, app, service string) *ocispec.Platform {
	apps, err := MyService.Compose().List(ctx)
	if err != nil {
		return nil
	}
	running, ok := apps[app]
	if !ok {
		return nil
	}

	return pulledPlatform(running, service)
}

// pulledPlatform is the platform compose pulls a service of app for: its `platform:`, else the
// project's DOCKER_DEFAULT_PLATFORM, else this box's. Service "" is the app's main one. nil when
// the platform cannot be read.
func pulledPlatform(app *ComposeApp, service string) *ocispec.Platform {
	if service == "" {
		service = mainService(app)
	}
	if _, ok := app.Services[service]; !ok && len(app.Services) == 1 {
		for name := range app.Services {
			service = name
		}
	}
	s := app.Services[service]
	if s.Platform == "" {
		s.Platform = app.Environment["DOCKER_DEFAULT_PLATFORM"]
	}

	return platformOf(s)
}

// platformOf is the platform compose pulls service for: its `platform:`, else this box's. nil
// when its `platform:` cannot be read.
func platformOf(service types.ServiceConfig) *ocispec.Platform {
	if service.Platform == "" {
		host := platforms.DefaultSpec()
		return &host
	}
	p, err := platforms.Parse(service.Platform)
	if err != nil {
		return nil
	}

	return &p
}

// runsPulled says compose keeps a container on the image service's tag holds now: the digest
// compose gives that image for the service (composeImageDigest) is the one it labelled the
// container with. Any doubt says no.
func runsPulled(ctx context.Context, cli imageTagger, c container.Summary, service types.ServiceConfig) bool {
	recorded := c.Labels[api.ImageDigestLabel]
	if recorded == "" {
		return false
	}
	inspected, err := cli.ImageInspect(ctx, service.Image, client.ImageInspectWithManifests(true))
	if err != nil {
		// an engine before API 1.48 gives no manifests: compose then labels the image ID
		if inspected, err = cli.ImageInspect(ctx, service.Image); err != nil {
			return false
		}
	}
	digest, ok := composeImageDigest(inspected, service.Platform)

	return ok && digest == recorded
}

// composeImageDigest is the digest compose v5 labels a container with (com.docker.compose.image)
// for an image and a service's `platform:`, as its localContentDigest selects it: the FIRST
// available image manifest for the platform, else a lone available one, else the image ID. ok is
// false when it cannot be told: a `platform:` unread, or the image not for the pinned platform
// (compose pulls again).
func composeImageDigest(inspected client.ImageInspectResult, platform string) (digest string, ok bool) {
	var matcher platforms.Matcher = platforms.Default()
	if platform != "" {
		p, err := platforms.Parse(platform)
		if err != nil {
			return "", false
		}
		matcher = platforms.NewMatcher(p)
	}
	if len(inspected.Manifests) == 0 {
		return inspected.ID, platform == "" || matcher.Match(ocispec.Platform{
			OS: inspected.Os, Architecture: inspected.Architecture, Variant: inspected.Variant,
		})
	}

	var available []image.ManifestSummary
	for _, m := range inspected.Manifests {
		if m.Kind == image.ManifestKindImage && m.Available {
			available = append(available, m)
		}
	}
	for _, m := range available {
		if m.ImageData != nil && matcher.Match(m.ImageData.Platform) {
			return m.ID, true
		}
	}
	// compose labels these too, but pulls again for a pinned platform they do not satisfy
	if len(available) == 1 && platform == "" {
		return available[0].ID, true
	}

	return inspected.ID, platform == ""
}

// holdPulls keeps app-management's pulls off the tags while a decision taken on them stands. A
// variable so a test can see when it is let go.
var holdPulls = docker.HoldPulls

// allOn says every container runs the image id. None says no.
func allOn(containers []container.Summary, id string) bool {
	for _, c := range containers {
		if c.ImageID != id {
			return false
		}
	}

	return len(containers) > 0
}

// allRunPulled says every container of a service runs what its tag holds now (runsPulled). None
// says no.
func allRunPulled(ctx context.Context, cli imageTagger, containers []container.Summary, service types.ServiceConfig) bool {
	for _, c := range containers {
		if !runsPulled(ctx, cli, c, service) {
			return false
		}
	}

	return len(containers) > 0
}

// bringsNoNewImage says an update leaves every container of the app as it is: each container
// was created from the configuration `up` gives its service now, and runs, for its platform, what
// its service's tag holds after the pull. A copy before such an update would only stop the app
// and start it again (CasaOS#310). Any doubt says no.
func bringsNoNewImage(ctx context.Context, cli imageTagger, running, next *ComposeApp) bool {
	// compose also recreates for a network or a volume defined anew; a GPU is the box's to give
	if len(next.Services) != len(running.Services) || !reflect.DeepEqual(next.Networks, running.Networks) ||
		!reflect.DeepEqual(next.Volumes, running.Volumes) || !reflect.DeepEqual(next.Secrets, running.Secrets) ||
		!reflect.DeepEqual(next.Configs, running.Configs) || next.wantsGPU() {
		return false
	}
	listed, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", api.ProjectLabel+"="+running.Name),
	})
	if err != nil {
		return false
	}
	containers := map[string][]container.Summary{}
	for _, c := range listed.Items {
		if c.Labels[api.OneoffLabel] != "True" { // a `compose run` leftover is not what the app runs
			containers[c.Labels[api.ServiceLabel]] = append(containers[c.Labels[api.ServiceLabel]], c)
		}
	}

	for name, service := range next.Services {
		// a service built on this box may be built anew as it comes up: its tag does not tell yet
		if _, ok := running.Services[name]; !ok || service.Image == "" || service.Build != nil || len(containers[name]) == 0 {
			return false
		}
		// compose removes or adds replicas to the count asked
		if len(containers[name]) != service.GetScale() {
			return false
		}
		// compose pulls again as it creates, or recreates for an image a volume holds
		if policy, _, err := service.GetPullPolicy(); err != nil || (policy != types.PullPolicyMissing &&
			policy != types.PullPolicyIfNotPresent && policy != types.PullPolicyNever) {
			return false
		}
		for _, volume := range service.Volumes {
			if volume.Type == types.VolumeTypeImage {
				return false
			}
		}
		// compose recreates a container whose configuration hash is not the one it is given
		hash, err := createdConfigHash(name, service)
		if err != nil {
			return false
		}
		for _, c := range containers[name] {
			if c.Labels[api.ConfigHashLabel] != hash || !attachedAsDefined(c, service, next) || !runsPulled(ctx, cli, c, service) {
				return false
			}
		}
	}

	return true
}

// attachedAsDefined says a container is on every network and mounts every named volume its
// service defines in project: compose recreates one that is not.
func attachedAsDefined(c container.Summary, service types.ServiceConfig, project *ComposeApp) bool {
	for key := range service.Networks {
		if c.NetworkSettings == nil || c.NetworkSettings.Networks[project.Networks[key].Name] == nil {
			return false
		}
	}
	for _, volume := range service.Volumes {
		if volume.Type != types.VolumeTypeVolume || volume.Source == "" {
			continue
		}
		if !slices.ContainsFunc(c.Mounts, func(m container.MountPoint) bool {
			return m.Type == mount.TypeVolume && m.Name == project.Volumes[volume.Source].Name
		}) {
			return false
		}
	}

	return true
}

// createdConfigHash is the configuration hash compose labels a container of service with when
// `up` creates it: the service with the global variables `up` adds. A global changed since
// (its reapply failed) differs from what the container was made with.
func createdConfigHash(name string, service types.ServiceConfig) (string, error) {
	service.Environment = maps.Clone(service.Environment) // up's own adds to the map in place
	given := &ComposeApp{Services: types.Services{name: service}}
	given.injectEnvVariableToComposeApp()

	return compose.ServiceHash(given.Services[name])
}
