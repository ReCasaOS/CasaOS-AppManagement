package service

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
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

// The list is read against the images there are: one that is gone is dropped, from what is
// returned and from the file.
func TestAnEntryWhoseImageIsGoneIsDroppedWhenTheListIsRead(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))
	assert.NilError(t, keepImage(context.Background(), daemon, "app"))

	// "old" is removed by hand
	daemon.usage.Images = daemon.usage.Images[:1]
	kept, err := readKeptImages(daemon.usage.Images, true)
	assert.NilError(t, err)

	assert.Equal(t, len(kept), 1)
	assert.Equal(t, kept[0].Id, "app")
	assert.DeepEqual(t, keptIn(t), []string{"app"})
}

// While something runs on the box (a restore, a move of the data of Docker), what the daemon
// lists is not trusted with a write: the entry is left out of the report, not out of the file.
func TestNothingIsDroppedFromTheFileWhileAnOperationRuns(t *testing.T) {
	daemon := weeklyBox(t)
	assert.NilError(t, keepImage(context.Background(), daemon, "old"))
	daemon.usage.Images = daemon.usage.Images[:1]
	end, err := Begin("jellyfin", "update")
	assert.NilError(t, err)

	report, err := dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Kept), 0)
	assert.DeepEqual(t, keptIn(t), []string{"old"})

	end()
	report, err = dockerCleanup(context.Background(), daemon)
	assert.NilError(t, err)
	assert.Equal(t, len(report.Kept), 0)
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
