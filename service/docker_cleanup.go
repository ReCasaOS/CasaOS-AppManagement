package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/distribution/reference"
	dockertypes "github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"go.uber.org/zap"
)

// What apps left behind on the disk, and nothing an installed app could still want.
//
// Docker's own prunes judge by containers: an image or a volume no container holds is
// "unused". On this box that is wrong twice. A stopped app is a normal state, and an app
// whose containers are gone for a moment (an update between its down and its up, an app
// waiting for its storage) still owns its images and its data. So everything here is
// judged against the apps that are installed, and a doubt keeps the resource: a count the
// daemon could not give, a compose file that does not load, an operation that runs. And
// what any container there is holds, an app's or not, stopped or not, is kept too, read off
// the containers themselves (see containerHolds).

// ErrCleanupHeld is why images and volumes are not offered, or not deleted, right now.
// Detail names what could not be read, for the owner who has to mend it.
type ErrCleanupHeld struct{ Reason, Detail string }

func (e ErrCleanupHeld) Error() string {
	if e.Detail == "" {
		return e.Reason
	}

	return e.Reason + ": " + e.Detail
}

// The two reasons the report carries in `held`.
const (
	CleanupHeldBusy       = "busy"
	CleanupHeldUnreadable = "unreadable"
)

// cleanupProtection is what the installed apps claim, whether or not a container of
// theirs exists right now.
type cleanupProtection struct {
	// compose project names: a volume labelled with one is the app's
	Projects map[string]struct{}
	// image references, as imageKeys writes them
	Images map[string]struct{}
	// repositories of the images compose builds for a service that names none
	Repos map[string]struct{}
	// volume names, as Docker knows them
	Volumes map[string]struct{}
}

// imageKeys is a reference as the keys two spellings of it share: `nginx` and
// `docker.io/library/nginx:latest` are one image. A reference with a tag and a digest
// gives both keys. An error means the reference cannot be read, which protects.
func imageKeys(ref string) (repo string, keys []string, err error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", nil, err
	}
	repo = named.Name()
	if digested, ok := named.(reference.Digested); ok {
		keys = append(keys, repo+"@"+digested.Digest().String())
	}
	if tagged, ok := reference.TagNameOnly(named).(reference.Tagged); ok {
		// TagNameOnly leaves a digest-only reference without a tag
		keys = append(keys, repo+":"+tagged.Tag())
	}

	return repo, keys, nil
}

// repositoryOf is the repository of a reference whose tag or digest cannot be read, or
// nothing when the name cannot be read either.
func repositoryOf(ref string) string {
	name, _, _ := strings.Cut(ref, "@")
	// a colon after the last slash starts a tag; before it, it is the port of a registry
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		name = name[:colon]
	}
	named, err := reference.ParseNormalizedNamed(name)
	if err != nil {
		return ""
	}

	return named.Name()
}

// protect adds what one loaded app claims.
func (p *cleanupProtection) protect(project *types.Project) error {
	p.Projects[project.Name] = struct{}{}
	for name, service := range project.Services {
		if service.Image == "" {
			// compose names what it builds after the project and the service
			for _, built := range []string{project.Name + "-" + name, project.Name + "_" + name} {
				if repo, _, err := imageKeys(built); err == nil {
					p.Repos[repo] = struct{}{}
				}
			}

			continue
		}
		repo, keys, err := imageKeys(service.Image)
		if err != nil {
			// A reference Docker cannot read, `name@undefined` on a real box, names no
			// image the daemon holds: nothing was ever pulled under it, so it cannot hold
			// the cleanup. What can be read of it, the repository, is kept whole.
			if repo := repositoryOf(service.Image); repo != "" {
				p.Repos[repo] = struct{}{}
			}

			continue
		}
		if service.Build != nil {
			p.Repos[repo] = struct{}{}
		}
		for _, key := range keys {
			p.Images[key] = struct{}{}
		}
	}
	for key, volume := range project.Volumes {
		p.Volumes[volume.Name] = struct{}{}
		p.Volumes[project.Name+"_"+key] = struct{}{}
	}

	return nil
}

// appsProtection reads what every installed app claims: the stacks Docker Compose knows,
// the app folders on the disk, which is where an app without a container still is, and
// the apps built from a repository, whose files are in their clone. Any file that does
// not load is an error: what it claims is unknown, so nothing is offered.
var appsProtection = func(ctx context.Context) (cleanupProtection, error) {
	protection := cleanupProtection{
		Projects: map[string]struct{}{}, Images: map[string]struct{}{},
		Repos: map[string]struct{}{}, Volumes: map[string]struct{}{},
	}

	stacks, err := ListComposeStacks(ctx)
	if err != nil {
		return protection, err
	}
	files := map[string]string{}
	for _, stack := range stacks {
		protection.Projects[stack.ID] = struct{}{}
		files[stack.ID] = stack.ConfigFiles
	}

	// A missing folder is an error too: with no app at all on the disk, every image
	// would belong to nobody.
	folders, err := os.ReadDir(config.AppInfo.AppsPath)
	if err != nil {
		return protection, err
	}
	for _, folder := range folders {
		if !folder.IsDir() {
			continue
		}
		protection.Projects[folder.Name()] = struct{}{}
		if _, known := files[folder.Name()]; known {
			continue
		}
		file := filepath.Join(config.AppInfo.AppsPath, folder.Name(), common.ComposeYAMLFileName)
		if _, err := os.Stat(file); err == nil {
			files[folder.Name()] = file
		} else if !errors.Is(err, os.ErrNotExist) {
			return protection, err
		}
	}

	gitApps, err := GitAppNames()
	if err != nil {
		return protection, err
	}
	for _, name := range gitApps {
		protection.Projects[name] = struct{}{}
		if _, known := files[name]; known {
			continue
		}
		st, err := loadGitApp(name)
		if err != nil {
			return protection, fmt.Errorf("repository app `%s`: %w", name, err)
		}
		composeFiles, err := gitComposeFiles(st.Dir, filepath.Join(st.Dir, ".env"))
		if err != nil {
			return protection, fmt.Errorf("repository app `%s`: %w", name, err)
		}
		files[name] = strings.Join(composeFiles, ",")
	}

	for name, file := range files {
		app, err := claimsOf(name, file)
		if err != nil {
			return protection, fmt.Errorf("compose file of `%s`: %w", name, err)
		}
		if err := protection.protect((*types.Project)(app)); err != nil {
			return protection, err
		}
	}

	return protection, nil
}

// claimsOf loads an app for what it claims. A file compose would refuse to start, for a
// service that sets both `network_mode` and `networks` or the like, still says which
// images and which volumes are the app's: it is read again without those checks. A file
// that does not parse, or names an image that cannot be read, stays an error.
func claimsOf(name, file string) (*ComposeApp, error) {
	app, err := LoadComposeAppFromConfigFile(name, file)
	if err == nil {
		return app, nil
	}
	if lenient, again := loadComposeApp(name, file, cli.WithConsistency(false)); again == nil {
		return lenient, nil
	}

	return nil, err
}

// containerHolds is what the containers there are hold, running or stopped, an app's or
// not, read off the containers. The daemon's own counts do not say it all: an image's count
// of containers is made on the daemon's terms (on the containerd image store, through the
// platform manifest a container recorded when it was made, CasaOS#305), and a folder bound
// into a container counts for no volume, not even the volume whose data it is (CasaOS#306).
type containerHolds struct {
	// image ids
	images map[string]struct{}
	// volume names
	volumes map[string]struct{}
	// each folder a container sees, as pathForms writes it: what it binds, and where the
	// data of each volume it mounts is
	folders [][]string
}

// readContainerHolds lists every container, and the volumes they mount. An error is passed
// on: it is not "none".
func readContainerHolds(ctx context.Context, cli cleanupDaemon) (containerHolds, error) {
	list, err := cli.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return containerHolds{}, err
	}
	holds := containerHolds{images: map[string]struct{}{}, volumes: map[string]struct{}{}}
	var mountedImages []string
	for _, c := range list {
		holds.images[c.ImageID] = struct{}{}
		for _, m := range c.Mounts {
			switch m.Type {
			case mount.TypeVolume:
				holds.volumes[m.Name] = struct{}{}
			case mount.TypeBind:
				holds.folders = append(holds.folders, pathForms(m.Source))
			case mount.TypeImage:
				// another image's files (--mount type=image), named as the mount wrote it
				if m.Name != "" {
					mountedImages = append(mountedImages, m.Name)
				}
			}
		}
	}
	for _, ref := range mountedImages {
		inspected, err := cli.ImageInspect(ctx, ref)
		if cerrdefs.IsNotFound(err) {
			// no image goes by that name now: one untagged since is the daemon's to refuse
			continue
		}
		if err != nil {
			return containerHolds{}, err
		}
		holds.images[inspected.ID] = struct{}{}
	}
	if len(holds.volumes) == 0 {
		return holds, nil
	}
	// a volume made to bind a folder (o=bind) shows that folder, which can be another
	// volume's data or the folder of an app, to whoever mounts it by its name
	mounted, err := cli.VolumeList(ctx, volume.ListOptions{})
	if err != nil {
		return containerHolds{}, err
	}
	for _, v := range mounted.Volumes {
		if v == nil {
			continue
		}
		if _, held := holds.volumes[v.Name]; held {
			for _, folder := range volumeFolders(v) {
				holds.folders = append(holds.folders, pathForms(folder))
			}
		}
	}

	return holds, nil
}

// volumeFolders is where a volume's data is: its mount point, and for a volume made to bind
// a folder (driver_opts o=bind), that folder.
func volumeFolders(v *volume.Volume) []string {
	folders := []string{v.Mountpoint}
	for _, option := range strings.Split(v.Options["o"], ",") {
		if option == "bind" || option == "rbind" {
			folders = append(folders, v.Options["device"])
		}
	}

	return folders
}

// pathForms is a path as written and, when it differs, with its links followed: a folder
// reached through a link, or under a data folder of Docker that is a link, is the same one.
func pathForms(path string) []string {
	if path == "" {
		return nil
	}
	forms := []string{filepath.Clean(path)}
	if real := resolved(path); real != forms[0] {
		forms = append(forms, real)
	}

	return forms
}

// resolved is path followed as the kernel follows it, one name at a time: each link is
// followed, even one whose target is gone, and `..` is taken from where the path has got to,
// never cleaned away first. A name that does not exist is kept as written, so a folder
// removed since a stopped container bound it is still where the link pointed.
func resolved(path string) string {
	// a relative o=bind device is mounted from the daemon's folder, `/` under systemd and
	// on Docker Desktop (seen on 29.10.1)
	// shortcut: a daemon started from another folder mounts it elsewhere; read dockerd's /proc/<pid>/cwd if one ever is
	done, todo := "/", path
	for links := 0; todo != ""; {
		var name string
		name, todo, _ = strings.Cut(strings.TrimLeft(todo, "/"), "/")
		switch name {
		case "", ".":
			continue
		case "..":
			done = filepath.Dir(done)
			continue
		}
		next := filepath.Join(done, name)
		target, err := os.Readlink(next)
		if err != nil {
			// not a link, or not there
			done = next
			continue
		}
		if links++; links > 40 {
			// a loop, as the kernel counts one
			return filepath.Clean(path)
		}
		if filepath.IsAbs(target) {
			done = "/"
		}
		todo = target + "/" + todo
	}

	return done
}

// bindsFolder is true when a container binds the folder or a folder inside it. A bind of a
// folder that holds it (`/`, `/DATA`, Docker's data), as a backup or monitoring app has, does
// not: it would keep everything off the lists. Name by name (within): /x/app2 is not inside
// /x/app.
func (h containerHolds) bindsFolder(folder string) bool {
	for _, mine := range pathForms(folder) {
		for _, bound := range h.folders {
			for _, theirs := range bound {
				if within(theirs, mine) {
					return true
				}
			}
		}
	}

	return false
}

// holdsImage is true when a container was made from the image, by its id.
func (h containerHolds) holdsImage(id string) bool {
	_, held := h.images[id]

	return held
}

// holdsVolume is true when a container mounts the volume, or binds where its data is or the
// volume's own folder around `_data` (the local driver's layout, which deletes that whole
// folder with the volume). The folder of all volumes holds none.
func (h containerHolds) holdsVolume(v *volume.Volume) bool {
	if v == nil {
		// not measured, so where its data is cannot be told
		return true
	}
	if _, mounted := h.volumes[v.Name]; mounted {
		return true
	}
	folders := volumeFolders(v)
	if data := filepath.Clean(v.Mountpoint); filepath.Base(data) == "_data" {
		folders = append(folders, filepath.Dir(data))
	}

	return slices.ContainsFunc(folders, h.bindsFolder)
}

// heldNow reads the containers again right before a deletion: the list it deletes from can
// be minutes old, and a container made since holds what it names. It says why the deletion
// must not go ahead, or nothing.
func heldNow(ctx context.Context, cli cleanupDaemon, holds func(containerHolds) bool) string {
	now, err := readContainerHolds(ctx, cli)
	if err != nil {
		return "the containers cannot be read: " + err.Error()
	}
	if holds(now) {
		return "a container uses it now"
	}

	return ""
}

// leftoverImages is the tagged images no container holds, no installed app names and the
// owner does not keep (kept: their ids), biggest first. A dangling image is not listed: it
// is an old app version, counted apart.
func leftoverImages(images []*image.Summary, protection cleanupProtection, holds containerHolds, kept map[string]struct{}) []codegen.CleanupImage {
	out := []codegen.CleanupImage{}
	for _, img := range images {
		// -1 is "not counted": only a known zero is nobody's
		if img == nil || img.Containers != 0 {
			continue
		}
		if holds.holdsImage(img.ID) {
			continue
		}
		if _, isKept := kept[img.ID]; isKept {
			continue
		}
		tags := []string{}
		for _, tag := range img.RepoTags {
			if tag != "<none>:<none>" {
				tags = append(tags, tag)
			}
		}
		if len(tags) == 0 || imageClaimed(append(append([]string{}, tags...), img.RepoDigests...), protection) {
			continue
		}
		sort.Strings(tags)

		size := img.Size
		if img.SharedSize > 0 {
			size -= img.SharedSize
		}
		out = append(out, codegen.CleanupImage{Id: img.ID, Tags: tags, Size: size, Created: img.Created})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Size > out[j].Size })

	return out
}

// imageClaimed: an installed app names one of the references, or one cannot be read, or
// it is the image of a deployment from a repository, which that code removes itself.
func imageClaimed(refs []string, protection cleanupProtection) bool {
	for _, ref := range refs {
		if strings.Contains(ref, "<none>") {
			continue
		}
		// the image an app ran before its update, held for going back to it
		if strings.HasPrefix(strings.TrimPrefix(ref, "docker.io/"), beforeUpdateRepoRoot) {
			return true
		}
		repo, keys, err := imageKeys(ref)
		if err != nil {
			return true
		}
		if _, built := protection.Repos[repo]; built {
			return true
		}
		for _, key := range keys {
			if _, named := protection.Images[key]; named || strings.HasPrefix(key, repo+":git-") {
				return true
			}
		}
	}

	return false
}

// leftoverVolumes is the volumes no container holds and no installed app owns, biggest
// first. App is the compose project that made it, when Docker kept the label.
func leftoverVolumes(usage dockertypes.DiskUsage, protection cleanupProtection, holds containerHolds) []codegen.CleanupVolume {
	out := []codegen.CleanupVolume{}
	for _, volume := range usage.Volumes {
		// no usage data, or -1: not counted, so not nobody's
		if volume == nil || volume.Name == "" || volume.UsageData == nil || volume.UsageData.RefCount != 0 {
			continue
		}
		if holds.holdsVolume(volume) {
			continue
		}
		// a stack of the Swarm cluster may place its task back on this box, onto this data
		if volume.Labels["com.docker.stack.namespace"] != "" {
			continue
		}
		app := volume.Labels["com.docker.compose.project"]
		if _, owned := protection.Projects[app]; owned && app != "" {
			continue
		}
		if _, declared := protection.Volumes[volume.Name]; declared {
			continue
		}

		left := codegen.CleanupVolume{Name: volume.Name, Size: volume.UsageData.Size}
		if app != "" {
			left.App = &app
		}
		if created, err := time.Parse(time.RFC3339, volume.CreatedAt); err == nil {
			left.Created = &created
		}
		out = append(out, left)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Size > out[j].Size })

	return out
}

// buildCacheSize is what a prune of the build cache deletes: the records no build uses
// right now, shared ones too, as the daemon's prune report counts them. shared is the
// part images share: it is deleted from the cache, but what an image holds stays on the
// disk (CasaOS#314: 4.99 GB of cache, all shared, was shown as 24.58 KB).
func buildCacheSize(records []*build.CacheRecord) (total, shared int64) {
	for _, record := range records {
		if record == nil || record.InUse {
			continue
		}
		total += record.Size
		if record.Shared {
			shared += record.Size
		}
	}

	return total, shared
}

// cleanupDaemon is what the cleanup needs of the daemon. An interface, so a test can read
// back what was removed: the list of candidates is worth nothing if only it is tested.
type cleanupDaemon interface {
	DiskUsage(ctx context.Context, options dockertypes.DiskUsageOptions) (dockertypes.DiskUsage, error)
	ImageList(ctx context.Context, options image.ListOptions) ([]image.Summary, error)
	ImageInspect(ctx context.Context, imageID string, inspectOpts ...client.ImageInspectOption) (image.InspectResponse, error)
	ImageRemove(ctx context.Context, imageID string, options image.RemoveOptions) ([]image.DeleteResponse, error)
	VolumeRemove(ctx context.Context, volumeID string, force bool) error
	BuildCachePrune(ctx context.Context, opts build.CachePruneOptions) (*build.CachePruneReport, error)
	ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error)
	VolumeList(ctx context.Context, options volume.ListOptions) (volume.ListResponse, error)
}

func newCleanupDaemon() (*client.Client, error) {
	return engine.Docker.Client()
}

// leftovers reads the daemon and the apps once, for the kinds of thing asked: measuring
// every volume walks its files, and a deletion of images has no use for it. held is why
// images and volumes are not listed, when they are not; the build cache holds no data of
// any app and is always measured.
//
// holding is true for a caller that took beginCleanup: nothing else can run then, and
// the hold it sees is its own.
//
// kept is the images the owner keeps, read when the images are: the list of what exists
// that it is checked against is only whole then.
func leftovers(ctx context.Context, cli cleanupDaemon, holding bool, kinds ...dockertypes.DiskUsageObject) (usage dockertypes.DiskUsage, images []codegen.CleanupImage, volumes []codegen.CleanupVolume, kept []codegen.KeptImage, held ErrCleanupHeld, err error) {
	// what is kept after this moment is not judged by an inventory taken before it
	inventoryAt := time.Now()
	usage, err = cli.DiskUsage(ctx, dockertypes.DiskUsageOptions{Types: kinds})
	if err != nil {
		return usage, nil, nil, nil, held, err
	}
	images, volumes, kept = []codegen.CleanupImage{}, []codegen.CleanupVolume{}, []codegen.KeptImage{}
	// an install, an update, a restore or a build has images and volumes no container
	// holds yet
	busy := ""
	if !holding {
		busy = cleanupHeld()
	}
	if slices.Contains(kinds, dockertypes.ImageObject) {
		// before anything is offered, and an error here offers nothing: a list that cannot be
		// read is not an empty one. The file is never rewritten for an image that is missing.
		if kept, err = readKeptImages(ctx, cli, usage.Images, inventoryAt); err != nil {
			return usage, nil, nil, nil, held, err
		}
	}

	if busy != "" {
		return usage, images, volumes, kept, ErrCleanupHeld{Reason: busy}, nil
	}
	protection, err := appsProtection(ctx)
	if err != nil {
		// said in the log and in the report: one file that does not load holds
		// everything, and its name is the only way to mend it
		logger.Error("cleanup: what an app claims cannot be read, nothing is offered", zap.Error(err))

		return usage, images, volumes, kept, ErrCleanupHeld{Reason: CleanupHeldUnreadable, Detail: err.Error()}, nil
	}
	// read last, after the slow measure, so it is the freshest of what this was told
	holds, err := readContainerHolds(ctx, cli)
	if err != nil {
		return usage, nil, nil, nil, held, err
	}

	return usage, leftoverImages(usage.Images, protection, holds, keptSet(kept)), leftoverVolumes(usage, protection, holds), kept, held, nil
}

// DockerCleanup reports what a cleanup could free, and frees nothing.
func DockerCleanup(ctx context.Context) (*codegen.DockerCleanup, error) {
	cli, err := newCleanupDaemon()
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	return dockerCleanup(ctx, cli)
}

func dockerCleanup(ctx context.Context, cli cleanupDaemon) (*codegen.DockerCleanup, error) {
	usage, images, volumes, kept, held, err := leftovers(ctx, cli, false, dockertypes.ImageObject, dockertypes.VolumeObject, dockertypes.BuildCacheObject)
	if err != nil {
		return nil, err
	}

	cache, shared := buildCacheSize(usage.BuildCache)
	report := &codegen.DockerCleanup{
		BuildCache:       cache,
		BuildCacheShared: &shared,
		Images:           images,
		Volumes:          volumes,
		Orphans:          []string{},
		Held:             held.Reason,
		Kept:             kept,
	}
	// Listed even when an app cannot be read: the folder of an app that is gone is the
	// usual reason, and removing it is the way out. Not while something runs: an install
	// has its folder before it has a container.
	if held.Reason != CleanupHeldBusy {
		// containers that cannot be read leave no list that can be told empty from unknown
		holds, err := readContainerHolds(ctx, cli)
		if err != nil {
			return nil, err
		}
		if orphans, err := orphanFolders(ctx, holds); err == nil {
			report.Orphans = orphans
		} else {
			logger.Error("cleanup: the folders of the apps cannot be listed", zap.Error(err))
		}
	}
	if held.Detail != "" {
		report.Detail = &held.Detail
	}

	return report, nil
}

// PruneBuildCache deletes the build cache no build uses and reports what the daemon says
// it freed: the shared records are in that figure, so the disk can get back less.
func PruneBuildCache(ctx context.Context) (int64, error) {
	cli, err := newCleanupDaemon()
	if err != nil {
		return 0, err
	}
	defer cli.Close()

	return pruneBuildCache(ctx, cli)
}

// Held like the rest: a build that runs is about to use what this would delete.
func pruneBuildCache(ctx context.Context, cli cleanupDaemon) (int64, error) {
	end, err := beginCleanup()
	if err != nil {
		return 0, err
	}
	defer end()

	report, err := cli.BuildCachePrune(ctx, build.CachePruneOptions{All: true})
	if err != nil || report == nil {
		return 0, err
	}

	return int64(report.SpaceReclaimed), nil
}

// RemoveLeftoverImages deletes the images asked for that are still leftovers when it runs.
func RemoveLeftoverImages(ctx context.Context, ids []string) (*codegen.CleanupResult, error) {
	cli, err := newCleanupDaemon()
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	return removeLeftoverImages(ctx, cli, ids)
}

// The list is decided again here, against what the daemon and the apps say now: what the
// screen was drawn from may be minutes old, and an app may have been installed since.
func removeLeftoverImages(ctx context.Context, cli cleanupDaemon, ids []string) (*codegen.CleanupResult, error) {
	end, err := beginCleanup()
	if err != nil {
		return nil, err
	}
	defer end()

	_, images, _, kept, held, err := leftovers(ctx, cli, true, dockertypes.ImageObject)
	if err != nil {
		return nil, err
	}
	if held.Reason != "" {
		return nil, held
	}
	offered := map[string]codegen.CleanupImage{}
	for _, img := range images {
		offered[img.Id] = img
	}
	keeping := keptSet(kept)

	result := &codegen.CleanupResult{Removed: []string{}, Refused: map[string]string{}}
	for _, id := range ids {
		if _, isKept := keeping[id]; isKept {
			result.Refused[id] = keptRefusal
			continue
		}
		img, ok := offered[id]
		if !ok {
			result.Refused[id] = "not a leftover any more"
			continue
		}
		if why := removeLeftoverImage(ctx, cli, img); why != "" {
			result.Refused[id] = why
			continue
		}
		result.Removed = append(result.Removed, id)
		result.Size += img.Size
	}

	return result, nil
}

// imageRemoval makes the last look at what keeps an image and its removal one step, and a keep
// another: a keep that comes while an image is removed waits, then finds it gone; one that
// came first is read by the removal. Held for one image at a time, never across a list.
var imageRemoval sync.Mutex

// removalContext lets a removal outlive the request that asked for it: the daemon finishes it
// whether or not the client waits, and imageRemoval must be held until it has.
// shortcut: five minutes at most for one image, longer on a store slower than that.
func removalContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
}

// removeLeftoverImage deletes one image and says why it stays, or nothing when it is gone.
func removeLeftoverImage(ctx context.Context, cli cleanupDaemon, img codegen.CleanupImage) string {
	imageRemoval.Lock()
	defer imageRemoval.Unlock()

	// kept since the list was read: the owner's word is the last one
	isKept, readErr := keptNow(img.Id)
	if readErr != nil {
		return "the kept images cannot be read: " + readErr.Error()
	}
	if isKept {
		return keptRefusal
	}
	// the daemon refuses the last name of an image a container uses, not the others
	if why := heldNow(ctx, cli, func(h containerHolds) bool { return h.holdsImage(img.Id) }); why != "" {
		return why
	}
	// An image with one name goes by its id: that is the image checked above, whatever the
	// name does meanwhile, and the daemon takes it unforced. One with several names is refused
	// by id unless forced, and nothing here forces: it goes by each of its names. The last
	// name takes the image with it, which the daemon says with a Deleted line; without one
	// the image is still there, under a name this did not know.
	// A reference of another repository (a digest) can still keep it from going by id: its name
	// then goes by itself, and the image stays under that reference, as it did before.
	refs := img.Tags
	byID := len(refs) == 1
	if byID {
		refs = []string{img.Id, img.Tags[0]}
	}
	deleted, untagged := false, 0
	var failed error
	removing, done := removalContext(ctx)
	defer done()
	for at, tag := range refs {
		// a name is read by the daemon when it deletes: one that moved to another image since
		// the list was made would delete that one, which nothing here has looked at.
		// shortcut: for an image with several names the daemon has no removal by identity, so a
		// name can still move between this look and the delete; the window is one request, and
		// it takes an image only if a name is moved onto one nobody uses in that time.
		current, err := cli.ImageInspect(ctx, tag)
		if cerrdefs.IsNotFound(err) {
			continue
		}
		if err == nil && current.ID != img.Id {
			err = fmt.Errorf("the name %s is another image's now", tag)
		}
		if err != nil {
			failed = err
			break
		}
		// a request that has gone stops what was not sent yet; one sent is finished (removalContext)
		if err := ctx.Err(); err != nil {
			failed = err
			break
		}
		answers, err := cli.ImageRemove(removing, tag, image.RemoveOptions{})
		if err != nil {
			if byID && at == 0 && cerrdefs.IsConflict(err) {
				continue
			}
			failed = err
			break
		}
		untagged++
		for _, answer := range answers {
			deleted = deleted || answer.Deleted != ""
		}
		if byID && at == 0 {
			// by id the image went with its one name
			break
		}
	}
	switch {
	case failed != nil && untagged > 0:
		return fmt.Sprintf("%s (%d of its names were removed)", failed, untagged)
	case failed != nil:
		return failed.Error()
	case untagged == 0:
		return "not there under its names any more"
	case !deleted:
		return "its names were removed, the image is still referenced"
	}

	return ""
}

// RemoveLeftoverVolumes deletes the volumes asked for that are still leftovers when it runs.
func RemoveLeftoverVolumes(ctx context.Context, names []string) (*codegen.CleanupResult, error) {
	cli, err := newCleanupDaemon()
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	return removeLeftoverVolumes(ctx, cli, names)
}

func removeLeftoverVolumes(ctx context.Context, cli cleanupDaemon, names []string) (*codegen.CleanupResult, error) {
	end, err := beginCleanup()
	if err != nil {
		return nil, err
	}
	defer end()

	usage, _, volumes, _, held, err := leftovers(ctx, cli, true, dockertypes.VolumeObject)
	if err != nil {
		return nil, err
	}
	if held.Reason != "" {
		return nil, held
	}
	offered := map[string]codegen.CleanupVolume{}
	for _, volume := range volumes {
		offered[volume.Name] = volume
	}
	measured := map[string]*volume.Volume{}
	for _, v := range usage.Volumes {
		if v != nil {
			measured[v.Name] = v
		}
	}

	result := &codegen.CleanupResult{Removed: []string{}, Refused: map[string]string{}}
	for _, name := range names {
		volume, ok := offered[name]
		if !ok {
			result.Refused[name] = "not a leftover any more"
			continue
		}
		// the daemon knows a container that mounts the volume, not one that binds its folder
		if why := heldNow(ctx, cli, func(h containerHolds) bool { return h.holdsVolume(measured[name]) }); why != "" {
			result.Refused[name] = why
			continue
		}
		// never forced: a container that took the volume since keeps it
		if err := cli.VolumeRemove(ctx, name, false); err != nil {
			result.Refused[name] = err.Error()
			continue
		}
		result.Removed = append(result.Removed, name)
		if volume.Size > 0 {
			result.Size += volume.Size
		}
	}

	return result, nil
}

// orphanFolders is the folders among the apps that no container goes with: Docker Compose
// knows no stack of that name, and it is not an app built from a repository. An install
// that failed leaves one, and so does an app whose containers were removed by hand. The
// app is not on the dashboard, and its folder still claims its images and its volumes. A
// folder a container binds, itself or a folder inside it, is not one; a bind of the apps'
// folder or above holds none.
func orphanFolders(ctx context.Context, holds containerHolds) ([]string, error) {
	stacks, err := ListComposeStacks(ctx)
	if err != nil {
		return nil, err
	}
	known := map[string]struct{}{}
	for _, stack := range stacks {
		known[stack.ID] = struct{}{}
	}
	gitApps, err := GitAppNames()
	if err != nil {
		return nil, err
	}
	for _, name := range gitApps {
		known[name] = struct{}{}
	}

	folders, err := os.ReadDir(config.AppInfo.AppsPath)
	if err != nil {
		return nil, err
	}
	orphans := []string{}
	for _, folder := range folders {
		if _, has := known[folder.Name()]; !has && folder.IsDir() && !holds.bindsFolder(filepath.Join(config.AppInfo.AppsPath, folder.Name())) {
			orphans = append(orphans, folder.Name())
		}
	}
	sort.Strings(orphans)

	return orphans, nil
}

// removedAppsPath is where the folder of an app that is gone is moved: beside the folder
// of the apps, so on the same disk, and a rename is all it takes.
func removedAppsPath() string {
	return filepath.Join(filepath.Dir(filepath.Clean(config.AppInfo.AppsPath)), "apps-removed")
}

// RemoveOrphanFolders moves aside the folders asked for that are still orphans when it
// runs. Moved, not deleted: a folder holds the compose file of the app, which is its
// settings, and somebody who took its containers down by hand may want it back.
func RemoveOrphanFolders(ctx context.Context, names []string) (*codegen.CleanupResult, error) {
	cli, err := newCleanupDaemon()
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	return removeOrphanFolders(ctx, cli, names)
}

func removeOrphanFolders(ctx context.Context, cli cleanupDaemon, names []string) (*codegen.CleanupResult, error) {
	end, err := beginCleanup()
	if err != nil {
		return nil, err
	}
	defer end()

	holds, err := readContainerHolds(ctx, cli)
	if err != nil {
		return nil, err
	}
	orphans, err := orphanFolders(ctx, holds)
	if err != nil {
		return nil, err
	}

	result := &codegen.CleanupResult{Removed: []string{}, Refused: map[string]string{}}
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for _, name := range names {
		// a name is only ever one read off the folder itself: nothing asked for can
		// reach outside it
		if !slices.Contains(orphans, name) {
			result.Refused[name] = "not a folder without a container any more"
			continue
		}
		folder := filepath.Join(config.AppInfo.AppsPath, name)
		if why := heldNow(ctx, cli, func(h containerHolds) bool { return h.bindsFolder(folder) }); why != "" {
			result.Refused[name] = why
			continue
		}
		if err := os.MkdirAll(removedAppsPath(), 0o755); err != nil {
			result.Refused[name] = err.Error()
			continue
		}
		if err := os.Rename(folder, filepath.Join(removedAppsPath(), name+"-"+stamp)); err != nil {
			result.Refused[name] = err.Error()
			continue
		}
		result.Removed = append(result.Removed, name)
	}

	return result, nil
}
