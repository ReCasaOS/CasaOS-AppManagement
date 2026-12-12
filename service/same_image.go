package service

import (
	"context"
	"reflect"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/docker"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/containerd/platforms"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/docker/compose/v5/pkg/compose"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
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

// samePlatformImage says two digests a registry gave for image name the same manifest for this
// box's platform. Any doubt says no: they are then two images, as their digests say.
func samePlatformImage(image, a, b string) bool {
	if a == b {
		return true
	}

	host := platforms.DefaultSpec()
	pa, err := platformManifestOf(image, a, host)
	if err != nil {
		return false
	}
	pb, err := platformManifestOf(image, b, host)

	return err == nil && pa == pb
}

// publishedStill says the registry still publishes, under published, the image one of
// repoDigests names, for this box's platform.
func publishedStill(image string, repoDigests []string, published string) bool {
	for _, rd := range repoDigests {
		if _, digest, found := strings.Cut(rd, "@"); found && samePlatformImage(image, digest, published) {
			return true
		}
	}

	return false
}

// runsPulled says a container runs, for its platform, the very image ref holds now: the same
// image, or the manifest the daemon recorded the container was created from (Docker 28 and its
// containerd image store) among those ref holds. Any doubt says no.
func runsPulled(ctx context.Context, cli imageTagger, c container.Summary, ref string) bool {
	if c.ImageID == "" {
		return false
	}
	inspected, err := cli.ImageInspect(ctx, ref, client.ImageInspectWithManifests(true))
	if err != nil {
		// an engine before API 1.48 gives no manifests: the image ID alone says it
		if inspected, err = cli.ImageInspect(ctx, ref); err != nil {
			return false
		}
	}
	if inspected.ID == c.ImageID {
		return true
	}

	m := c.ImageManifestDescriptor
	if m == nil || m.Digest == "" {
		return false
	}
	for _, held := range inspected.Manifests {
		if held.Kind == image.ManifestKindImage && held.Available && held.ID == m.Digest.String() {
			return true
		}
	}

	return false
}

// bringsNoNewImage says an update leaves every container of the app on what it runs: next
// defines every service as running does, and each container runs, for its platform, what its
// service's tag holds after the pull. A copy before such an update would only stop the app and
// start it again (CasaOS#310). Any doubt says no.
func bringsNoNewImage(ctx context.Context, cli imageTagger, running, next *ComposeApp) bool {
	// compose also recreates for a network or a volume defined anew
	if len(next.Services) != len(running.Services) || !reflect.DeepEqual(next.Networks, running.Networks) ||
		!reflect.DeepEqual(next.Volumes, running.Volumes) || !reflect.DeepEqual(next.Secrets, running.Secrets) ||
		!reflect.DeepEqual(next.Configs, running.Configs) {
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
		was, ok := running.Services[name]
		if !ok || service.Image == "" || service.Build != nil || len(containers[name]) == 0 {
			return false
		}
		// what compose compares to recreate a container, its image named alike
		nextHash, err := compose.ServiceHash(service)
		if err != nil {
			return false
		}
		if wasHash, err := compose.ServiceHash(was); err != nil || wasHash != nextHash {
			return false
		}
		for _, c := range containers[name] {
			if !runsPulled(ctx, cli, c, service.Image) {
				return false
			}
		}
	}

	return true
}
