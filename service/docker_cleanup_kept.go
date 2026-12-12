package service

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/image"
	"go.uber.org/zap"
)

// Images the owner keeps out of the cleanup: a build environment, a base image kept for
// later, anything no container and no installed app names that must stay on the disk.
//
// The list lives in the cleanup file (CleanupStatePath), which the box's backup carries
// like the rest of the data folder. An image is known by its id and shown by the tags it
// had when it was kept; the daemon is the judge of what exists, so an entry whose image is
// gone is dropped the next time the images are read.

// ErrNoSuchImage is a request to keep an image the daemon does not hold.
var ErrNoSuchImage = errors.New("no such image")

// keptSet is the ids of a list of kept images.
func keptSet(kept []codegen.KeptImage) map[string]struct{} {
	set := make(map[string]struct{}, len(kept))
	for _, k := range kept {
		set[k.Id] = struct{}{}
	}

	return set
}

// readKeptImages is the kept list against the images the daemon holds now: an entry whose
// image is gone is left out of what is returned, and the file follows when persist is true.
// images must be the whole list of the daemon's images, taken at asOf, or every entry would
// be taken for gone: one kept after asOf is not judged by it. The list of images is not proof
// of an image being gone, though: an entry missing from it is asked of the daemon by its id, and
// goes only when the daemon says it has no such image. persist is false while an
// operation runs on the box (a restore, a move of the data of Docker), when what the daemon
// lists is not to be trusted with a write. An unreadable file is an error, never an empty
// list: nothing is offered for deletion on a list that could not be read.
func readKeptImages(ctx context.Context, cli cleanupDaemon, images []*image.Summary, asOf time.Time, persist bool) ([]codegen.KeptImage, error) {
	cleanupStateLock.Lock()
	defer cleanupStateLock.Unlock()

	state, err := readCleanupState()
	if err != nil {
		return nil, err
	}
	held := make(map[string]struct{}, len(images))
	for _, img := range images {
		if img != nil {
			held[img.ID] = struct{}{}
		}
	}
	kept := []codegen.KeptImage{}
	for _, k := range state.Kept {
		if _, there := held[k.Id]; there || !k.KeptAt.Before(asOf) || !imageIsGone(ctx, cli, k.Id) {
			kept = append(kept, k)
		}
	}
	if persist && len(kept) != len(state.Kept) {
		state.Kept = kept
		// the list returned is right whether or not the file could be written
		if err := writeCleanupState(state); err != nil {
			logger.Error("cleanup: the images no longer there cannot be dropped from the kept list", zap.Error(err))
		}
	}

	return kept, nil
}

// imageIsGone is true only when the daemon says it has no such image. Its list of images
// leaves out some that exist (the parents of a build, the intermediates of the classic
// builder under the containerd store), and a daemon that cannot answer proves nothing.
func imageIsGone(ctx context.Context, cli cleanupDaemon, id string) bool {
	_, err := cli.ImageInspect(ctx, id)

	return cerrdefs.IsNotFound(err)
}

// keptIDs reads the kept list without looking at the daemon: for what only has to leave
// kept images alone.
func keptIDs() (map[string]struct{}, error) {
	cleanupStateLock.Lock()
	defer cleanupStateLock.Unlock()

	state, err := readCleanupState()
	if err != nil {
		return nil, err
	}

	return keptSet(state.Kept), nil
}

// keptNow reads the list again right before a deletion, like heldNow does for the
// containers: the list the deletion started from can be minutes old. It says whether the
// image must stay; an error is a list that cannot be read, on which nothing is deleted.
func keptNow(id string) (bool, error) {
	kept, err := keptIDs()
	if err != nil {
		return false, err
	}
	_, isKept := kept[id]

	return isKept, nil
}

// keptRefusal is what a deletion says of an image the owner keeps.
const keptRefusal = "kept: stop keeping it first"

// KeepImage marks an image as kept, by its id.
func KeepImage(ctx context.Context, id string) error {
	cli, err := newCleanupDaemon()
	if err != nil {
		return err
	}
	defer cli.Close()

	return keepImage(ctx, cli, id)
}

func keepImage(ctx context.Context, cli cleanupDaemon, id string) error {
	if id == "" {
		return ErrNoSuchImage
	}
	// after an image being removed, which it then finds gone (see imageRemoval)
	imageRemoval.Lock()
	defer imageRemoval.Unlock()

	// one image asked for, not the measure of every image: a name or a short id the daemon
	// resolves gives another id, and is no key
	inspected, err := cli.ImageInspect(ctx, id)
	if cerrdefs.IsNotFound(err) || (err == nil && inspected.ID != id) {
		return ErrNoSuchImage
	}
	if err != nil {
		return err
	}
	tags := []string{}
	for _, tag := range inspected.RepoTags {
		if tag != "<none>:<none>" {
			tags = append(tags, tag)
		}
	}

	cleanupStateLock.Lock()
	defer cleanupStateLock.Unlock()

	state, err := readCleanupState()
	if err != nil {
		return err
	}
	entry := codegen.KeptImage{Id: id, Tags: tags, KeptAt: time.Now().UTC()}
	if at := slices.IndexFunc(state.Kept, func(k codegen.KeptImage) bool { return k.Id == id }); at >= 0 {
		// kept already: the time it was first kept stays, the tags are the ones it has now
		entry.KeptAt = state.Kept[at].KeptAt
		state.Kept[at] = entry
	} else {
		state.Kept = append(state.Kept, entry)
	}

	return writeCleanupState(state)
}

// StopKeepingImage takes the mark off an image. An image that is not kept is not an error.
func StopKeepingImage(id string) error {
	cleanupStateLock.Lock()
	defer cleanupStateLock.Unlock()

	state, err := readCleanupState()
	if err != nil {
		return err
	}
	rest := slices.DeleteFunc(slices.Clone(state.Kept), func(k codegen.KeptImage) bool { return k.Id == id })
	if len(rest) == len(state.Kept) {
		return nil
	}
	state.Kept = rest

	return writeCleanupState(state)
}
