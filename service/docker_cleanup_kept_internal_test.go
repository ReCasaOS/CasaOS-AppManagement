package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"gotest.tools/v3/assert"
)

// keptIn is the ids on the kept list, as the cleanup file holds it.
func keptIn(t *testing.T) []string {
	t.Helper()
	state, err := readCleanupState()
	assert.NilError(t, err)
	out := []string{}
	for _, k := range state.Kept {
		out = append(out, k.Id)
	}

	return out
}

func TestAnImageIsKeptByItsIdWithTheTagsItHas(t *testing.T) {
	daemon := weeklyBox(t)

	assert.NilError(t, keepImage(context.Background(), daemon, "old"))

	state, err := readCleanupState()
	assert.NilError(t, err)
	assert.Equal(t, len(state.Kept), 1)
	assert.Equal(t, state.Kept[0].Id, "old")
	assert.DeepEqual(t, state.Kept[0].Tags, []string{"linuxserver/jellyfin:10.8", "jf:old"})
	assert.Assert(t, time.Since(state.Kept[0].KeptAt) < time.Minute)
}

// An id that is no image on the daemon is nothing to keep: the list would only hold it
// until it is dropped.
func TestAnImageTheDaemonDoesNotHoldIsNotKept(t *testing.T) {
	daemon := weeklyBox(t)

	// a name the daemon resolves to an image is no id: it would be a key nothing matches
	daemon.refs = map[string]string{"jf:old": "old"}
	for _, id := range []string{"unknown", "", "sha256:../../etc", "jf:old"} {
		assert.ErrorIs(t, keepImage(context.Background(), daemon, id), ErrNoSuchImage, id)
	}
	assert.DeepEqual(t, keptIn(t), []string{})

	// and a daemon that cannot be asked is not "no such image"
	daemon.inspectErr = errors.New("daemon down")
	assert.Assert(t, keepImage(context.Background(), daemon, "old") != nil)
	assert.Assert(t, !errors.Is(keepImage(context.Background(), daemon, "old"), ErrNoSuchImage))
	assert.DeepEqual(t, keptIn(t), []string{})
}

func TestKeepingAnImageAgainChangesNothingButItsTags(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))
	first, err := readCleanupState()
	assert.NilError(t, err)

	daemon.usage.Images[1].RepoTags = []string{"jf:old", "jf:older"}
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))

	again, err := readCleanupState()
	assert.NilError(t, err)
	assert.Equal(t, len(again.Kept), 1)
	assert.Assert(t, again.Kept[0].KeptAt.Equal(first.Kept[0].KeptAt), "the time it was first kept stays")
	assert.DeepEqual(t, again.Kept[0].Tags, []string{"jf:old", "jf:older"})
}

func TestAnImageStopsBeingKeptAndAnotherOneIsNotAnError(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))
	assert.NilError(t, keepImage(context.Background(), daemon, "app"))

	assert.NilError(t, StopKeepingImage("old"))
	assert.DeepEqual(t, keptIn(t), []string{"app"})

	assert.NilError(t, StopKeepingImage("old"))
	assert.NilError(t, StopKeepingImage("never kept"))
	assert.DeepEqual(t, keptIn(t), []string{"app"})
}

// The list is read against the images there are: one that is gone is left out of what is
// returned. Its entry stays in the file: it costs nothing, and the id is a content hash.
func TestAnEntryWhoseImageIsGoneIsLeftOutOfTheReportButNotOutOfTheFile(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))
	assert.NilError(t, keepImage(context.Background(), daemon, "app"))

	// "old" is removed by hand
	daemon.usage.Images = daemon.usage.Images[:1]
	kept, err := readKeptImages(context.Background(), daemon, daemon.usage.Images, time.Now().Add(time.Second))
	assert.NilError(t, err)

	assert.Equal(t, len(kept), 1)
	assert.Equal(t, kept[0].Id, "app")
	assert.DeepEqual(t, keptIn(t), []string{"old", "app"})
}

// The daemon's list of images leaves out some that exist (the parents of a build, the
// intermediates of the classic builder): an entry missing from it is asked of the daemon, and
// goes only when the daemon says it has no such image.
func TestAnImageTheListLeavesOutButTheDaemonHoldsStaysKept(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))

	daemon.usage.Images = daemon.usage.Images[:1]
	daemon.refs = map[string]string{"old": "old"}
	kept, err := readKeptImages(context.Background(), daemon, daemon.usage.Images, time.Now().Add(time.Second))
	assert.NilError(t, err)

	assert.Equal(t, len(kept), 1)
	assert.DeepEqual(t, keptIn(t), []string{"old"})
}

// A daemon that cannot answer proves nothing: the entry stays, in the report and in the file.
func TestAnImageTheDaemonCannotBeAskedAboutStaysKept(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))

	daemon.usage.Images = daemon.usage.Images[:1]
	daemon.inspectErr = errors.New("the daemon is busy")
	kept, err := readKeptImages(context.Background(), daemon, daemon.usage.Images, time.Now().Add(time.Second))
	assert.NilError(t, err)

	assert.Equal(t, len(kept), 1)
	assert.DeepEqual(t, keptIn(t), []string{"old"})
}

// A daemon that started on empty storage (a disk mounted late, a move of the data of Docker)
// holds no image: the report lists no kept image then, and no mark is lost. They are back when
// the images are.
func TestADaemonOnEmptyStorageLosesNoMark(t *testing.T) {
	daemon := weeklyBox(t)
	images := daemon.usage.Images
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))
	assert.NilError(t, keepImage(context.Background(), daemon, "app"))

	daemon.usage.Images = nil
	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Kept), 0)
	assert.DeepEqual(t, keptIn(t), []string{"old", "app"})

	daemon.usage.Images = images
	report, err = dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Kept), 2)
	assert.DeepEqual(t, keptIn(t), []string{"old", "app"})
}

// A mark that is not shown any more is still one to take off, and the image is listed again once
// it does not come back.
func TestAMarkOfAnImageThatIsGoneCanStillBeTakenOff(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))
	daemon.usage.Images = daemon.usage.Images[:1]

	assert.NilError(t, StopKeepingImage("old"))
	assert.DeepEqual(t, keptIn(t), []string{})
}

// A deletion of volumes reads no image: a list taken against no image at all would drop
// every entry.
func TestADeletionOfVolumesLeavesTheKeptListAlone(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))

	_, err := removeLeftoverVolumes(context.Background(), daemon, []string{"scratch"})
	assert.NilError(t, err)

	assert.DeepEqual(t, keptIn(t), []string{"old"})
}

// The history and the switch of the weekly cleanup rewrite the same file.
func TestTheWeeklyHistoryAndSwitchKeepTheKeptList(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))

	_, err := SetCleanupWeekly(true, wednesday)
	assert.NilError(t, err)
	RecordManualCleanup(CleanupRunImages, 1, 10)

	assert.DeepEqual(t, keptIn(t), []string{"old"})
}

func TestAKeptImageIsLeftOutOfTheReportAndTheReportSaysWhichAreKept(t *testing.T) {
	daemon := weeklyBox(t)
	before, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.DeepEqual(t, ids(before.Images), []string{"old"})
	assert.Equal(t, len(before.Kept), 0)

	assert.NilError(t, keepImage(context.Background(), daemon, "old"))
	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)

	assert.DeepEqual(t, ids(report.Images), []string{})
	assert.Equal(t, len(report.Kept), 1)
	assert.Equal(t, report.Kept[0].Id, "old")
	assert.DeepEqual(t, report.Kept[0].Tags, []string{"linuxserver/jellyfin:10.8", "jf:old"})

	// and it is listed again when the owner stops keeping it
	assert.NilError(t, StopKeepingImage("old"))
	report, err = dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.DeepEqual(t, ids(report.Images), []string{"old"})
	assert.Equal(t, len(report.Kept), 0)
}

// Said while an operation runs too: nothing is offered then, and the owner can still see
// what they keep.
func TestTheKeptListIsReadWhileAnOperationRuns(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))
	end, err := Begin("jellyfin", "update")
	assert.NilError(t, err)
	defer end()

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)

	assert.Equal(t, report.Held, CleanupHeldBusy)
	assert.Equal(t, len(report.Kept), 1)
}

// The server decides, whatever the screen drew: the id of a kept image sent to the deletion
// is refused and never reaches the daemon.
func TestAKeptImageIsNeverDeletedEvenWhenTheClientAsksForIt(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))

	result, err := removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.NilError(t, err)

	assert.Equal(t, len(result.Removed), 0)
	assert.Equal(t, result.Refused["old"], keptRefusal)
	assert.Equal(t, len(daemon.images), 0, "the daemon was asked to delete nothing")

	// and once it is no longer kept, the same request deletes it
	assert.NilError(t, StopKeepingImage("old"))
	result, err = removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.NilError(t, err)
	assert.DeepEqual(t, result.Removed, []string{"old"})
}

// keepsOnRead keeps an image the first time the containers are read: after the deletion has
// listed what it may delete, before it deletes.
type keepsOnRead struct {
	*fakeCleanupDaemon
	t    *testing.T
	id   string
	done bool
}

func (d *keepsOnRead) ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error) {
	if !d.done {
		d.done = true
		assert.NilError(d.t, keepImage(ctx, d.fakeCleanupDaemon, d.id))
	}

	return d.fakeCleanupDaemon.ContainerList(ctx, options)
}

func TestAnImageKeptSinceTheListWasReadStays(t *testing.T) {
	daemon := &keepsOnRead{fakeCleanupDaemon: weeklyBox(t), t: t, id: "old"}

	result, err := removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.NilError(t, err)

	assert.Equal(t, len(result.Removed), 0)
	assert.Equal(t, result.Refused["old"], keptRefusal)
	assert.Equal(t, len(daemon.images), 0)
}

// A list that cannot be read is not an empty one: nothing is offered and nothing goes.
func TestNothingIsOfferedOrDeletedWhenTheKeptListCannotBeRead(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, os.WriteFile(CleanupStatePath, []byte("{not json"), 0o600))

	_, err := dockerCleanup(context.Background(), daemon)
	assert.Assert(t, err != nil)

	_, err = removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.Assert(t, err != nil)
	assert.Equal(t, len(daemon.images), 0)
}

func TestLeftoverImagesLeaveOutTheKeptOnes(t *testing.T) {
	images := []*image.Summary{
		{ID: "one", RepoTags: []string{"alpine:3.20"}},
		{ID: "two", RepoTags: []string{"alpine:3.19"}},
	}

	got := leftoverImages(images, emptyProtection(), containerHolds{}, keptSet([]codegen.KeptImage{{Id: "two"}}))

	assert.DeepEqual(t, ids(got), []string{"one"})
}

// What the Sunday night cleanup takes does not change: the old versions and the build
// cache, never a tagged image of no app, kept or not. An image the owner keeps that lost its
// tag is not an old version.
func TestTheWeeklyRunLeavesTheKeptImagesAlone(t *testing.T) {
	daemon := weeklyBox(t)
	daemon.usage.Images = append(daemon.usage.Images, &image.Summary{ID: "left"})
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))
	assert.NilError(t, keepImage(context.Background(), daemon, "left"))

	runWeeklyCleanup(context.Background(), daemon, nextSunday, nextSunday.Add(time.Minute))

	// "left" is dangling and kept, "left-too" is not kept, "old" is tagged: the one goes
	assert.DeepEqual(t, daemon.images, []string{"left-too"})
	assert.Assert(t, daemon.pruned != nil && daemon.pruned.All)
	assert.DeepEqual(t, keptIn(t), []string{"old", "left"})
}

// An image kept after the inventory of the daemon was taken is not judged by it: its image may
// well be one the inventory did not have.
func TestAnEntryKeptAfterTheInventoryIsNotDropped(t *testing.T) {
	daemon := weeklyBox(t)
	inventoryAt := time.Now().Add(-time.Minute)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))

	kept, err := readKeptImages(context.Background(), daemon, nil, inventoryAt)
	assert.NilError(t, err)

	assert.Equal(t, len(kept), 1)
	assert.DeepEqual(t, keptIn(t), []string{"old"})
}

// A name is read by the daemon when it deletes. One that points at another image than the one
// checked would delete that one: it is refused, and nothing is asked of the daemon.
func TestANameThatMovedToAnotherImageIsNotDeleted(t *testing.T) {
	daemon := weeklyBox(t)
	daemon.refs = map[string]string{"jf:old": "somebody-elses"}

	result, err := removeLeftoverImages(context.Background(), daemon, []string{"old"})
	assert.NilError(t, err)

	assert.Equal(t, len(result.Removed), 0)
	assert.Assert(t, result.Refused["old"] != "")
	assert.Equal(t, len(daemon.images), 0, "the daemon was asked to delete nothing")
}

// An image with one name goes by its id, which is the image that was checked whatever the name
// does meanwhile; one with several names is refused by id unless forced, and goes by its names.
func TestAnImageWithOneNameIsRemovedByItsIdAndOneWithSeveralByItsNames(t *testing.T) {
	daemon := weeklyBox(t)
	daemon.usage.Images = append(daemon.usage.Images, &image.Summary{ID: "solo", RepoTags: []string{"solo:1"}})
	// the name moved to another image after the list was made
	daemon.refs = map[string]string{"solo:1": "somebody-elses"}

	result, err := removeLeftoverImages(context.Background(), daemon, []string{"solo", "old"})
	assert.NilError(t, err)

	assert.DeepEqual(t, result.Removed, []string{"solo", "old"})
	assert.DeepEqual(t, daemon.images, []string{"solo", "jf:old", "linuxserver/jellyfin:10.8"})
}

// An image with one name that another repository's digest also references is refused by id: its
// name goes by itself, and the image stays under that reference, as it did before removal by id.
func TestAnImageWithOneNameAndAnotherReferenceLosesItsNameOnly(t *testing.T) {
	daemon := weeklyBox(t)
	daemon.usage.Images = append(daemon.usage.Images, &image.Summary{ID: "solo", RepoTags: []string{"solo:1"}})
	daemon.refuse = map[string]error{"solo": fmt.Errorf("conflict: must be forced: %w", cerrdefs.ErrConflict)}
	daemon.lingers = map[string]bool{"solo:1": true}

	result, err := removeLeftoverImages(context.Background(), daemon, []string{"solo"})
	assert.NilError(t, err)

	assert.Equal(t, len(result.Removed), 0)
	assert.Assert(t, result.Refused["solo"] != "")
	assert.DeepEqual(t, daemon.images, []string{"solo:1"})
}

// blocksRemoval holds the first removal until it is let go.
type blocksRemoval struct {
	*fakeCleanupDaemon
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (d *blocksRemoval) ImageRemove(ctx context.Context, ref string, options image.RemoveOptions) ([]image.DeleteResponse, error) {
	d.once.Do(func() { close(d.entered) })
	<-d.release

	return d.fakeCleanupDaemon.ImageRemove(ctx, ref, options)
}

// The look at the kept list and the removal are one step: a keep that comes while an image is
// being removed waits for it.
func TestAKeepWaitsForTheRemovalOfAnImageUnderWay(t *testing.T) {
	daemon := &blocksRemoval{fakeCleanupDaemon: weeklyBox(t), entered: make(chan struct{}), release: make(chan struct{})}
	removed := make(chan *codegen.CleanupResult, 1)
	go func() {
		result, err := removeLeftoverImages(context.Background(), daemon, []string{"old"})
		assert.Check(t, err)
		removed <- result
	}()
	<-daemon.entered

	kept := make(chan error, 1)
	go func() { kept <- keepImage(context.Background(), daemon, "old") }()
	select {
	case <-kept:
		t.Fatal("the keep did not wait for the removal")
	case <-time.After(100 * time.Millisecond):
	}

	close(daemon.release)
	result := <-removed
	assert.DeepEqual(t, result.Removed, []string{"old"})
	assert.Check(t, <-kept)
}

// leavesWhenSent is a client that goes away just as its removal reaches the daemon, and records
// whether the context of each removal was canceled by it.
type leavesWhenSent struct {
	*fakeCleanupDaemon
	leave    context.CancelFunc
	canceled []bool
}

func (d *leavesWhenSent) ImageRemove(ctx context.Context, ref string, options image.RemoveOptions) ([]image.DeleteResponse, error) {
	d.leave()
	d.canceled = append(d.canceled, ctx.Err() != nil)

	return d.fakeCleanupDaemon.ImageRemove(ctx, ref, options)
}

// The daemon finishes a removal whether or not the client waits, and the lock is held until it
// has: a request that goes away cannot let a keep in while the image is still being deleted.
func TestARemovalSentIsNotStoppedByARequestThatLeaves(t *testing.T) {
	gone, leave := context.WithCancel(context.Background())
	daemon := &leavesWhenSent{fakeCleanupDaemon: weeklyBox(t), leave: leave}

	result, err := removeLeftoverImages(gone, daemon, []string{"old"})
	assert.NilError(t, err)
	// the first name was sent, then the request left: the rest is not sent
	assert.Equal(t, len(result.Removed), 0)
	assert.Assert(t, result.Refused["old"] != "")
	assert.DeepEqual(t, daemon.canceled, []bool{false})

	daemon = &leavesWhenSent{fakeCleanupDaemon: weeklyBox(t)}
	gone, daemon.leave = context.WithCancel(context.Background())
	freed, err := pruneOldVersion(gone, daemon, image.Summary{ID: "left"})
	assert.NilError(t, err)
	assert.Assert(t, freed)
	assert.DeepEqual(t, daemon.canceled, []bool{false})
}

// A request that has gone before anything was sent stops there: nothing is deleted.
func TestARemovalNotSentYetIsStoppedByARequestThatLeaves(t *testing.T) {
	daemon := weeklyBox(t)
	gone, leave := context.WithCancel(context.Background())
	leave()

	result, err := removeLeftoverImages(gone, daemon, []string{"old"})
	assert.NilError(t, err)
	assert.Equal(t, len(result.Removed), 0)
	assert.Assert(t, result.Refused["old"] != "")
	freed, err := pruneOldVersion(gone, daemon, image.Summary{ID: "left"})
	assert.Assert(t, err != nil)
	assert.Assert(t, !freed)

	assert.Equal(t, len(daemon.images), 0)
}

// The file that cannot be read is named in the error: it is the only thing to mend.
func TestAnUnreadableCleanupFileIsNamedInTheError(t *testing.T) {
	weeklyBox(t)
	assert.NilError(t, os.WriteFile(CleanupStatePath, []byte("{not json"), 0o600))

	_, err := readCleanupState()

	assert.ErrorContains(t, err, CleanupStatePath)
}

// A list that cannot be read stops the pass with its error: it is not an image kept, nor a
// reason to go on to the next one.
func TestAnOldVersionIsNotPrunedOnAListThatCannotBeRead(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, os.WriteFile(CleanupStatePath, []byte("{not json"), 0o600))

	freed, err := pruneOldVersion(context.Background(), daemon, image.Summary{ID: "left"})

	assert.Assert(t, err != nil)
	assert.Assert(t, !freed)
	assert.Equal(t, len(daemon.images), 0)
}

// keepsDuringPrune keeps the next old version while the first is being removed, as the owner
// can after the list of old versions was made.
type keepsDuringPrune struct {
	*fakeCleanupDaemon
	t *testing.T
}

func (d *keepsDuringPrune) ImageRemove(ctx context.Context, ref string, options image.RemoveOptions) ([]image.DeleteResponse, error) {
	answer, err := d.fakeCleanupDaemon.ImageRemove(ctx, ref, options)
	if ref == "left" {
		cleanupStateLock.Lock()
		state, readErr := readCleanupState()
		assert.Check(d.t, readErr)
		state.Kept = append(state.Kept, codegen.KeptImage{Id: "left-too", Tags: []string{}, KeptAt: time.Now()})
		assert.Check(d.t, writeCleanupState(state))
		cleanupStateLock.Unlock()
	}

	return answer, err
}

func TestAnOldVersionKeptSinceTheListWasMadeIsNotPruned(t *testing.T) {
	daemon := &keepsDuringPrune{fakeCleanupDaemon: weeklyBox(t), t: t}

	freed, err := pruneDanglingImages(context.Background(), daemon)
	assert.NilError(t, err)

	assert.Equal(t, freed.Count, 1)
	assert.DeepEqual(t, daemon.images, []string{"left"})
}
