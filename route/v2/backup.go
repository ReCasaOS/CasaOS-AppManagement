package v2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ReCasaOS/CasaOS-AppManagement/codegen"
	"github.com/ReCasaOS/CasaOS-AppManagement/common"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/rclone"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/restic"
	"github.com/ReCasaOS/CasaOS-AppManagement/service"
	"github.com/ReCasaOS/CasaOS-Common/utils"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

// stampLayout names a run inside a destination. Sortable, and with nothing in it
// a filesystem objects to -- a colon is not a character every destination accepts
// in a path, and this is read back by people in file browsers.
const stampLayout = "2006-01-02T15-04-05Z"

// BackupDestinations lists the destinations, by name.
//
// Names only. What a destination needs to be reached is rclone's to keep, and a
// secret that is never read back out through an API is a secret that cannot leak
// through one.
func (a *AppManagement) BackupDestinations(ctx echo.Context) error {
	names, err := rclone.NewClient().Destinations()
	if err != nil {
		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BackupDestinationsOK{
		Message: utils.Ptr("OK"),
		Data:    &names,
	})
}

// SetBackupDestination adds or replaces one.
func (a *AppManagement) SetBackupDestination(ctx echo.Context, name codegen.BackupDestinationName) error {
	var spec codegen.BackupDestinationSpec
	if err := ctx.Bind(&spec); err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	parameters := map[string]string{}
	if spec.Parameters != nil {
		parameters = *spec.Parameters
	}

	root := ""
	if spec.Root != nil {
		root = *spec.Root
	}

	var err error
	if spec.Encrypt != nil && *spec.Encrypt {
		password := ""
		if spec.Password != nil {
			password = *spec.Password
		}
		err = rclone.NewClient().CreateEncryptedDestination(string(name), spec.Backend, root, parameters, password)
	} else {
		err = rclone.NewClient().CreateDestination(string(name), spec.Backend, root, parameters)
	}
	if err != nil {
		return signInError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("destination `%s` saved", name)),
	})
}

// GetBackupDestination says which backend a destination reaches, and whether it is encrypted.
func (a *AppManagement) GetBackupDestination(ctx echo.Context, name codegen.BackupDestinationName) error {
	backend, encrypted, err := rclone.NewClient().DestinationBackend(string(name))
	if err != nil {
		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BackupDestinationOK{
		Message: utils.Ptr("OK"),
		Data:    &codegen.BackupDestinationInfo{Backend: backend, Encrypted: encrypted},
	})
}

// UpdateBackupDestination changes some options of the backend under a destination and keeps the rest (CasaOS#176).
func (a *AppManagement) UpdateBackupDestination(ctx echo.Context, name codegen.BackupDestinationName) error {
	var spec codegen.BackupDestinationUpdate
	if err := ctx.Bind(&spec); err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}
	if len(spec.Parameters) == 0 {
		message := "nothing to change"
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}
	if err := rclone.NewClient().UpdateDestination(string(name), spec.Parameters); err != nil {
		return signInError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("destination `%s` changed", name)),
	})
}

// DeleteBackupRun removes one backup from a destination. The run log keeps its
// record: that a backup was taken and later deleted is history worth keeping.
func (a *AppManagement) DeleteBackupRun(ctx echo.Context, name codegen.BackupDestinationName, app codegen.BackupApp, stamp codegen.BackupStamp) error {
	if app == "" || stamp == "" {
		message := "a backup is named by its app and its stamp"
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}
	// whatever its case: a destination that ignores case finds the folder under any of them
	if service.ReservedBackupName(string(app)) && !isOwner(ctx) {
		return forbidden(ctx)
	}

	if err := restic.NewRouter().Purge(ctx.Request().Context(), string(name), path.Join(string(app), string(stamp))); err != nil {
		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("backup `%s` of `%s` deleted from `%s`", stamp, app, name)),
	})
}

// DeleteBackupDestination forgets one. What was copied there stays there.
func (a *AppManagement) DeleteBackupDestination(ctx echo.Context, name codegen.BackupDestinationName) error {
	user, err := syncUsing(string(name))
	if err != nil {
		return backupBadRequest(ctx, err)
	}
	if user != "" {
		// the task's name is the owner's
		if !isOwner(ctx) {
			return backupBadRequest(ctx, errors.New("used by a sync task"))
		}

		return backupBadRequest(ctx, fmt.Errorf("used by the sync task %s", user))
	}
	if err := rclone.NewClient().DeleteDestination(string(name)); err != nil {
		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("destination `%s` forgotten; anything already copied there is untouched", name)),
	})
}

// CheckBackupDestination asks a destination whether it is reachable.
func (a *AppManagement) CheckBackupDestination(ctx echo.Context, name codegen.BackupDestinationName) error {
	client := rclone.NewClient()
	// a drive of this box that is not the destination's own says so, rather than the space of another disk
	if err := client.DriveReady(string(name), false); err != nil {
		return backupError(ctx, err)
	}
	space, err := client.CheckDestination(string(name))
	if err != nil {
		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BackupDestinationCheckOK{
		Message: utils.Ptr("OK"),
		Data: &codegen.BackupDestinationSpace{
			Used: space.Used, Free: space.Free, Total: space.Total,
		},
	})
}

// BackupDestinationRestic says whether a destination keeps its backups with restic.
func (a *AppManagement) BackupDestinationRestic(ctx echo.Context, name codegen.BackupDestinationName) error {
	state := &codegen.BackupDestinationRestic{
		Available: restic.Available(),
		Enabled:   restic.New().Enabled(string(name)),
		Kept:      restic.New().Held(string(name)),
	}

	// how the last check went is a nicety: a file that cannot be read says nothing here
	if checks, err := service.ResticChecks(); err == nil {
		if last, ok := checks[string(name)]; ok {
			state.LastCheck = &codegen.BackupDestinationResticCheck{At: last.At, Ok: last.OK}
			if last.Error != "" {
				state.LastCheck.Error = utils.Ptr(last.Error)
			}
		}
	}

	return ctx.JSON(http.StatusOK, codegen.BackupDestinationResticOK{Message: utils.Ptr("OK"), Data: state})
}

// CheckBackupDestinationRestic starts a check of the repository now and returns; the
// answer is the destination's restic state once it is over.
func (a *AppManagement) CheckBackupDestinationRestic(ctx echo.Context, name codegen.BackupDestinationName) error {
	if !restic.New().Held(string(name)) {
		return backupBadRequest(ctx, fmt.Errorf("`%s` does not keep its backups with restic", name))
	}

	// detached from the request, as a backup is: the check outlives the answer
	if _, started := service.StartResticCheck(context.Background(), time.Now(), service.NewResticChecker(), string(name)); !started {
		message := "a repository is being checked already; each check reads a whole repository, so one runs at a time"
		return ctx.JSON(http.StatusConflict, codegen.ResponseConflict{Message: &message})
	}

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("checking the restic repository of `%s`", name)),
	})
}

// EnableBackupDestinationRestic switches a destination to restic and hands back
// the password of its repository (read back later by BackupDestinationResticPassword).
func (a *AppManagement) EnableBackupDestinationRestic(ctx echo.Context, name codegen.BackupDestinationName) error {
	var spec codegen.BackupDestinationResticSpec
	if err := ctx.Bind(&spec); err != nil {
		return backupBadRequest(ctx, err)
	}

	password := ""
	if spec.Password != nil {
		password = *spec.Password
	}

	password, err := restic.New().Enable(ctx.Request().Context(), string(name), password)
	if err != nil {
		// each of these is something the person can fix; the rest is a failure to report
		if errors.Is(err, restic.ErrNotInstalled) || errors.Is(err, restic.ErrAlreadyEnabled) || errors.Is(err, restic.ErrWrongPassword) || errors.Is(err, restic.ErrKeyKept) {
			return backupBadRequest(ctx, err)
		}

		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BackupDestinationResticPasswordOK{
		Message: utils.Ptr("OK"),
		Data:    &codegen.BackupDestinationResticPassword{Password: password},
	})
}

// BackupDestinationResticPassword reads back the password of a destination's
// repository, for its owner to keep away from this box.
func (a *AppManagement) BackupDestinationResticPassword(ctx echo.Context, name codegen.BackupDestinationName) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	password, err := restic.New().Password(string(name))
	if err != nil {
		if errors.Is(err, restic.ErrNotKept) {
			return backupBadRequest(ctx, err)
		}

		return backupError(ctx, err)
	}

	// a secret: not to be kept by a browser or a proxy on the way
	ctx.Response().Header().Set("Cache-Control", "no-store")

	return ctx.JSON(http.StatusOK, codegen.BackupDestinationResticPasswordOK{
		Message: utils.Ptr("OK"),
		Data:    &codegen.BackupDestinationResticPassword{Password: password},
	})
}

// DisableBackupDestinationRestic sends the next backups of a destination back to
// rclone. Nothing is deleted: the repository and its key stay, and it can be taken
// up again.
func (a *AppManagement) DisableBackupDestinationRestic(ctx echo.Context, name codegen.BackupDestinationName) error {
	if err := restic.New().Disable(string(name)); err != nil {
		if errors.Is(err, restic.ErrNotKept) {
			return backupBadRequest(ctx, err)
		}

		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("the next backups of `%s` are stamped copies again; its restic repository is kept and still read", name)),
	})
}

// BackupComposeApp starts a backup and returns.
//
// A copy takes as long as it takes, so nothing waits for it here. What the caller
// gets back is that it started, and where it is going; the rest arrives on the
// message bus, like every other long operation in this service.
func (a *AppManagement) BackupComposeApp(ctx echo.Context, id codegen.ComposeAppID) error {
	if id == "" {
		message := ErrComposeAppIDNotProvided.Error()
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	var request codegen.BackupRequest
	if err := ctx.Bind(&request); err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	if request.Destination == "" {
		message := "a backup needs a destination"
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	composeApps, err := service.MyService.Compose().List(ctx.Request().Context())
	if err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
	}

	composeApp, ok := composeApps[id]
	if !ok {
		message := fmt.Sprintf("compose app `%s` not found", id)
		return ctx.JSON(http.StatusNotFound, codegen.ResponseNotFound{Message: &message})
	}

	holdStill := holdStillFrom(request)
	keep := keepFrom(request)
	stamp := time.Now().UTC().Format(stampLayout)

	// Detached from the request: the copy outlives it by design, and a caller that
	// closes its connection must not cancel a backup half-written.
	backgroundCtx := common.WithProperties(context.Background(), PropertiesFromQueryParams(ctx))

	go runBackupInBackground(backgroundCtx, composeApp, request.Destination, stamp, holdStill, keep)

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("backing `%s` up to `%s` as `%s`", id, request.Destination, stamp)),
	})
}

func runBackupInBackground(ctx context.Context, composeApp *service.ComposeApp, destination, stamp string, holdStill bool, keep int) {
	client := restic.NewRouter()
	manifest, err := service.BackupOnDemand(ctx, composeApp, service.MyService.Docker(), client, service.BackupOptions{
		Destination: destination,
		Stamp:       stamp,
		HoldStill:   holdStill,
	})
	if err != nil {
		logger.Error("backup failed",
			zap.Error(err), zap.String("app", composeApp.Name), zap.String("destination", destination), zap.String("stamp", stamp))

		return
	}

	logger.Info("backup finished",
		zap.String("app", composeApp.Name), zap.String("destination", destination), zap.String("stamp", stamp),
		zap.Int("copied", len(manifest.Operations)), zap.Int("skipped", len(manifest.Skipped)))

	// Only after a backup that landed: retention after a failure could drop a
	// good backup in favour of nothing.
	service.ApplyRetention(ctx, destination, composeApp.Name, keep, client)
}

// backupError answers rclone's failures.
//
// The daemon not running and a destination being wrong are the same HTTP status
// and completely different problems, so the message has to carry the difference:
// one is fixed by starting a service, the other by correcting a bucket name.
func backupError(ctx echo.Context, err error) error {
	message := err.Error()

	return ctx.JSON(http.StatusInternalServerError, codegen.ResponseInternalServerError{Message: &message})
}

// holdStillFrom reads whether to stop the app, defaulting to stopping it.
//
// Copying a database while it is writing produces a backup that looks fine and
// does not restore. A field the request omits arrives nil, and nil has to mean
// the safe answer here rather than the zero value -- Go's zero for a bool is
// false, which would quietly turn every request that forgot the field into a hot
// copy.
func holdStillFrom(request codegen.BackupRequest) bool {
	if request.HoldStill == nil {
		return true
	}

	return *request.HoldStill
}

// keepFrom is the retention a request asks for, or zero for none: an absent
// field keeps everything, and so does anything that is not a count.
func keepFrom(request codegen.BackupRequest) int {
	if request.Keep == nil || *request.Keep <= 0 {
		return 0
	}

	return *request.Keep
}

// BackupSchedules lists the standing arrangements.
func (a *AppManagement) BackupSchedules(ctx echo.Context) error {
	schedules, err := service.BackupSchedules()
	if err != nil {
		return backupError(ctx, err)
	}

	visible := visibleFilter(ctx)
	now := service.BoxNow()
	out := make([]codegen.BackupSchedule, 0, len(schedules))
	for _, schedule := range schedules {
		if !visible(schedule.App) {
			continue
		}
		out = append(out, toCodegenSchedule(schedule, now))
	}

	return ctx.JSON(http.StatusOK, codegen.BackupSchedulesOK{
		Message: utils.Ptr("OK"), Data: &out,
	})
}

// SetBackupSchedules replaces the lot.
//
// Every schedule is checked before any is saved. A list saved half-valid is a box
// where some backups run and some silently never will, and nothing on the screen
// tells the two apart.
func (a *AppManagement) SetBackupSchedules(ctx echo.Context, params codegen.SetBackupSchedulesParams) error {
	var incoming []codegen.BackupSchedule
	if err := ctx.Bind(&incoming); err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	// What is already on disk, so a LastRun the screen never saw is not lost --
	// losing it makes every schedule fire again at the next tick.
	existing, err := service.BackupSchedules()
	if err != nil {
		return backupError(ctx, err)
	}

	lastRuns := map[string]time.Time{}
	// Names by row, not by pair: a daily and a weekly row of one app and destination
	// keep a name each when an older client sends both without one.
	names := map[string][]string{}
	for _, schedule := range existing {
		key := schedule.App + "\x00" + schedule.Destination
		lastRuns[key] = schedule.LastRun
		names[key] = append(names[key], schedule.Name)
	}
	seen := map[string]int{}

	schedules := make([]service.BackupSchedule, 0, len(incoming))
	for _, item := range incoming {
		schedule := fromCodegenSchedule(item)
		schedule.LastRun = lastRuns[schedule.App+"\x00"+schedule.Destination]

		// A name left out of the body is kept, like LastRun: a screen or a Fleet
		// master from before names would otherwise wipe every one. Sent empty,
		// it clears.
		key := schedule.App + "\x00" + schedule.Destination
		nth := seen[key]
		seen[key]++
		if item.Name == nil {
			if kept := names[key]; len(kept) > 0 {
				schedule.Name = kept[min(nth, len(kept)-1)]
			}
		} else if name, err := cleanScheduleName(*item.Name); err != nil {
			message := err.Error()
			return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
		} else {
			schedule.Name = name
		}

		if _, err := service.IsDue(schedule, time.Now()); err != nil {
			message := err.Error()
			return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
		}

		schedules = append(schedules, schedule)
	}

	if err := service.GuardCloneSchedules(existing, schedules, params.ConfirmShared != nil && *params.ConfirmShared); err != nil {
		if errors.Is(err, service.ErrCloneSharedDestination) {
			message := err.Error()
			return ctx.JSON(http.StatusConflict, codegen.ResponseConflict{Message: &message})
		}

		return backupError(ctx, err)
	}

	if err := service.SaveBackupSchedules(schedules); err != nil {
		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("%d schedule(s) saved", len(schedules))),
	})
}

// ForceBackupSchedules runs the enabled schedules now, or those the body narrows to, and
// answers once they have started: 202 when one did, 409 when none could, 404 when none matched.
func (a *AppManagement) ForceBackupSchedules(ctx echo.Context) error {
	var body codegen.ForceBackupSchedulesJSONBody
	if err := ctx.Bind(&body); err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	request := service.ForceRequest{}
	for _, field := range []struct{ from, into *string }{{body.App, &request.App}, {body.Destination, &request.Destination}} {
		if field.from == nil {
			continue
		}
		if *field.from == "" {
			return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{
				Message: utils.Ptr("app and destination, when given, cannot be empty"),
			})
		}
		*field.into = *field.from
	}

	result, err := service.ForceSchedules(ctx.Request().Context(), request, service.NewScheduledBackupRunner())
	if errors.Is(err, service.ErrNoSuchSchedule) {
		return ctx.JSON(http.StatusNotFound, codegen.ResponseNotFound{Message: utils.Ptr(err.Error())})
	}
	if err != nil && !errors.Is(err, service.ErrUpgradeOpen) && !errors.Is(err, service.ErrRebuildOpen) {
		return backupError(ctx, err)
	}

	data := codegen.BackupForceResult{Started: []codegen.BackupForceTarget{}, Refused: []codegen.BackupForceRefusal{}}
	for _, schedule := range result.Started {
		data.Started = append(data.Started, codegen.BackupForceTarget{App: schedule.App, Destination: schedule.Destination})
	}
	reasons := []string{}
	for _, refusal := range result.Refused {
		data.Refused = append(data.Refused, codegen.BackupForceRefusal(refusal))
		reasons = append(reasons, fmt.Sprintf("%s to %s: %s", refusal.App, refusal.Destination, refusal.Reason))
	}

	switch {
	case err != nil:
		return ctx.JSON(http.StatusConflict, codegen.BackupForceOK{Message: utils.Ptr(err.Error()), Data: &data})
	case len(data.Started) == 0:
		return ctx.JSON(http.StatusConflict, codegen.BackupForceOK{
			Message: utils.Ptr("nothing started: " + strings.Join(reasons, "; ")), Data: &data,
		})
	}

	return ctx.JSON(http.StatusAccepted, codegen.BackupForceOK{
		Message: utils.Ptr(fmt.Sprintf("%d backup(s) started", len(data.Started))), Data: &data,
	})
}

// BackupRuns is what happened, newest first, failures included.
func (a *AppManagement) BackupRuns(ctx echo.Context) error {
	records, err := service.BackupRuns()
	if err != nil {
		return backupError(ctx, err)
	}

	out := runsFor(ctx, records)
	return ctx.JSON(http.StatusOK, codegen.BackupRunsOK{
		Message: utils.Ptr("OK"), Data: &out,
	})
}

// runsFor is the runs of the apps the caller sees. The engine's error text can name the box's
// folders: a user sees that a run failed (its error is not empty), not why.
func runsFor(ctx echo.Context, records []service.BackupRunRecord) []codegen.BackupRunRecord {
	visible, owner := visibleFilter(ctx), isOwner(ctx)
	out := make([]codegen.BackupRunRecord, 0, len(records))
	for _, record := range records {
		if !visible(record.App) {
			continue
		}
		// a stop from the interface keeps its first words, which the dashboard reads; never what follows (a folder)
		if !owner && record.Error != "" {
			if strings.HasPrefix(record.Error, service.ErrStoppedFromInterface.Error()) {
				record.Error = service.ErrStoppedFromInterface.Error()
			} else {
				record.Error = "failed"
			}
		}
		// nor the names of the linked apps the caller does not see
		record.AlsoStopped, record.NotStopped = only(record.AlsoStopped, visible), only(record.NotStopped, visible)
		out = append(out, backupRunOut(record))
	}

	return out
}

// maxScheduleName is how long a schedule's name may be, in characters.
const maxScheduleName = 60

// cleanScheduleName trims a name and refuses what would not sit on one line of a
// card: longer than the limit, or holding a line break or other control character.
func cleanScheduleName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > maxScheduleName {
		return "", fmt.Errorf("a schedule name is at most %d characters", maxScheduleName)
	}
	// U+2028 and U+2029 are not control characters, and break a line all the same.
	if strings.IndexFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) }) >= 0 {
		return "", errors.New("a schedule name is one line of text")
	}

	return name, nil
}

func toCodegenSchedule(schedule service.BackupSchedule, now time.Time) codegen.BackupSchedule {
	weekday := int(schedule.Weekday)
	every := string(schedule.Every)
	lastRun := schedule.LastRun

	out := codegen.BackupSchedule{
		Name: &schedule.Name, App: schedule.App, Destination: schedule.Destination,
		Every: codegen.BackupScheduleEvery(every), At: schedule.At,
		Weekday: &weekday, Keep: &schedule.Keep,
		HoldStill: &schedule.HoldStill, Enabled: &schedule.Enabled,
		LastRun: &lastRun,
	}

	// An unreadable time of day leaves the slots out: a listing that fails for one
	// bad schedule hides all the others (the scheduler reports the bad one).
	if schedule.Enabled {
		if last, next, err := service.ScheduleSlots(schedule, now); err == nil {
			out.LastSlot, out.NextSlot = &last, &next
		}
	}

	return out
}

func fromCodegenSchedule(item codegen.BackupSchedule) service.BackupSchedule {
	schedule := service.BackupSchedule{
		App: item.App, Destination: item.Destination,
		Every: service.ScheduleEvery(item.Every), At: item.At,
	}

	if item.Weekday != nil {
		schedule.Weekday = time.Weekday(*item.Weekday)
	}
	if item.Keep != nil {
		schedule.Keep = *item.Keep
	}
	if item.HoldStill != nil {
		schedule.HoldStill = *item.HoldStill
	}
	if item.Enabled != nil {
		schedule.Enabled = *item.Enabled
	}

	return schedule
}

// RestoreBackup puts an app back from a backup, in the background.
func (a *AppManagement) RestoreBackup(ctx echo.Context) error {
	var request codegen.RestoreRequest
	if err := ctx.Bind(&request); err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	opts := service.RestoreOptions{Destination: request.Destination, App: request.App, Stamp: request.Stamp}
	if request.Paths != nil {
		opts.Paths = *request.Paths
	}
	switch {
	case opts.Destination == "":
		return backupBadRequest(ctx, service.ErrRestoreNeedsDestination)
	case opts.App == "":
		return backupBadRequest(ctx, service.ErrRestoreNeedsApp)
	case opts.Stamp == "":
		return backupBadRequest(ctx, service.ErrRestoreNeedsStamp)
	}
	// the chosen files are not an app, and come back path by path only
	if opts.App == service.FilesBackupName {
		return restoreFilesInBackground(ctx, request, opts)
	}
	if request.Into != nil {
		return backupBadRequest(ctx, errors.New("only the chosen files are put back aside or in place"))
	}
	// said now rather than from the background, where only the run log would hear it
	if len(opts.Paths) > 0 {
		if opts.App == service.SystemBackupName {
			return backupBadRequest(ctx, service.ErrRestoreBoxInParts)
		}
		if err := service.CheckRestorePaths(opts.Paths); err != nil {
			return backupBadRequest(ctx, err)
		}
	}

	backgroundCtx := common.WithProperties(context.Background(), PropertiesFromQueryParams(ctx))

	// The box itself is not an app: no compose file to install, and the files
	// come back under services that are stopped for it.
	if opts.App == service.SystemBackupName {
		go func() {
			report, err := service.SystemRestoreOnDemand(backgroundCtx, restic.NewRouter(), service.Systemd(), service.SystemRestoreOptions{
				Destination: opts.Destination, Stamp: opts.Stamp,
			})
			if err != nil {
				logger.Error("restore of the box failed", zap.Error(err), zap.String("destination", opts.Destination), zap.String("stamp", opts.Stamp))
				return
			}
			logger.Info("restore of the box finished", zap.Int("restored", len(report.Restored)), zap.Int("missing", len(report.Missing)))
		}()

		return ctx.JSON(http.StatusOK, codegen.BaseResponse{
			Message: utils.Ptr(fmt.Sprintf("restoring this box from `%s` as of `%s`", opts.Destination, opts.Stamp)),
		})
	}

	composeApps, err := service.MyService.Compose().List(ctx.Request().Context())
	if err != nil {
		return backupError(ctx, err)
	}
	// nil when the app is not installed: the restore installs it first, from the
	// compose file the backup holds
	installed := composeApps[opts.App]
	if installed == nil && len(opts.Paths) > 0 {
		return backupBadRequest(ctx, service.ErrRestorePathsNeedApp)
	}

	go func() {
		report, err := service.RestoreOnDemand(backgroundCtx, installed, service.MyService.Docker(), restic.NewRouter(), installFromBackup, opts)
		if err != nil {
			logger.Error("restore failed",
				zap.Error(err), zap.String("app", opts.App), zap.String("destination", opts.Destination), zap.String("stamp", opts.Stamp))
			return
		}

		logger.Info("restore finished",
			zap.String("app", opts.App), zap.String("destination", opts.Destination), zap.String("stamp", opts.Stamp),
			zap.Int("restored", len(report.Restored)), zap.Int("missing", len(report.Missing)), zap.Bool("installed", report.Installed))
	}()

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("restoring `%s` from `%s` as of `%s`", opts.App, opts.Destination, opts.Stamp)),
	})
}

// restoreFilesInBackground puts paths of a backup of the chosen files back, aside unless the
// request says in place. Owner only. The aside folder is made before the answer, which names it.
func restoreFilesInBackground(ctx echo.Context, request codegen.RestoreRequest, opts service.RestoreOptions) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	if len(opts.Paths) == 0 {
		return backupBadRequest(ctx, service.ErrRestoreFilesWhole)
	}
	if err := service.CheckRestorePaths(opts.Paths); err != nil {
		return backupBadRequest(ctx, err)
	}
	inPlace := false
	if request.Into != nil {
		switch *request.Into {
		case codegen.Aside:
		case codegen.InPlace:
			inPlace = true
		default:
			return backupBadRequest(ctx, errors.New("into is aside or in_place"))
		}
	}

	// held from before the aside folder is made until the restore ends: emptying it meanwhile is a 409
	release, err := service.HoldFilesRestore()
	if err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusConflict, codegen.ResponseConflict{Message: &message})
	}
	filesOpts := service.FilesRestoreOptions{Destination: opts.Destination, Stamp: opts.Stamp, Paths: opts.Paths, Held: true}
	where := "in place"
	if !inPlace {
		aside, err := service.NewFilesAsideFolder(opts.Stamp)
		if err != nil {
			release()
			return backupError(ctx, err)
		}
		filesOpts.Aside, where = aside, "aside in "+aside
	}

	backgroundCtx := common.WithProperties(context.Background(), PropertiesFromQueryParams(ctx))
	go func() {
		defer release()
		report, err := service.FilesRestoreOnDemand(backgroundCtx, restic.NewRouter(), filesOpts)
		if err != nil {
			logger.Error("restore of the chosen files failed", zap.Error(err), zap.String("destination", opts.Destination), zap.String("stamp", opts.Stamp))
			return
		}
		logger.Info("restore of the chosen files finished", zap.Int("restored", len(report.Restored)), zap.Int("missing", len(report.Missing)))
	}()

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("putting %d path(s) of `%s` back %s", len(opts.Paths), opts.Stamp, where)),
	})
}

// EmptyBackupFilesRestored deletes what restores of the chosen files put aside. Owner only.
func (a *AppManagement) EmptyBackupFilesRestored(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	if err := service.EmptyFilesAside(); err != nil {
		if errors.Is(err, service.ErrFilesRestoreRunning) {
			message := err.Error()
			return ctx.JSON(http.StatusConflict, codegen.ResponseConflict{Message: &message})
		}
		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.ResponseOK{Message: utils.Ptr("OK")})
}

func backupBadRequest(ctx echo.Context, err error) error {
	message := err.Error()

	return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
}

// installFromBackup puts an app that is not installed back from the compose file
// its backup holds, and its .env when there was one, and waits until its
// containers exist -- so that its named volumes exist and can be restored into.
//
// This is Install without the store lookup and without the goroutine: a restore
// has to know the app is there before it starts copying into it.
func installFromBackup(ctx context.Context, name string, compose, env []byte) (*service.ComposeApp, error) {
	workingDirectory, err := service.MyService.Compose().PrepareWorkingDirectory(name)
	if err != nil {
		return nil, err
	}

	yamlFilePath := filepath.Join(workingDirectory, common.ComposeYAMLFileName)
	if err := os.WriteFile(yamlFilePath, compose, 0o600); err != nil {
		return nil, err
	}
	if env != nil {
		if err := os.WriteFile(filepath.Join(workingDirectory, ".env"), env, 0o600); err != nil {
			return nil, err
		}
	}

	composeApp, err := service.LoadComposeAppFromConfigFile(name, yamlFilePath)
	if err != nil {
		return nil, err
	}

	// back on Docker, whatever an install that failed left written. One whose containers are still
	// there, under a compose file that does not load, stays on its engine
	stacks, err := service.ListComposeStacks(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(stacks, func(s api.Stack) bool { return s.ID == name }) {
		if err := service.PodmanApps.Set(name, false); err != nil {
			return nil, err
		}
	}
	if err := composeApp.PullAndInstall(ctx); err != nil {
		return nil, err
	}

	return composeApp, nil
}

// backupRunOut is the record as the API shows it.
//
// Field by field, because the generated type is pointers and the service type
// is not -- and a field forgotten here is a field the dashboard and the install
// check never see. The restore flag was forgotten here first: the log had it,
// the API did not, and the check waited two minutes for a run it had already
// been handed. The test beside this compares the two encodings whole, so the
// next field added to the record cannot be dropped here silently.
func backupRunOut(record service.BackupRunRecord) codegen.BackupRunRecord {
	return codegen.BackupRunRecord{
		App: &record.App, Destination: &record.Destination, Stamp: &record.Stamp,
		StartedAt: &record.StartedAt, FinishedAt: &record.FinishedAt,
		Scheduled: &record.Scheduled, ContainersStopped: &record.ContainersStopped,
		Copied: &record.Copied, SkippedCount: &record.SkippedCount, Bytes: &record.Bytes,
		Error: &record.Error, Restore: &record.Restore, Warning: &record.Warning,
		FleetAsOf:   timeOrNil(record.FleetAsOf),
		AlsoStopped: namesOrNil(record.AlsoStopped), NotStopped: namesOrNil(record.NotStopped),
	}
}

// namesOrNil leaves an empty list out of the answer.
func namesOrNil(names []string) *[]string {
	if len(names) == 0 {
		return nil
	}

	return &names
}

// timeOrNil leaves a zero time out of the answer.
func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}

	return &t
}

// BackupDestinationRuns is what a destination holds: the apps it has backups
// of, their runs newest first, and whether this box runs each app now.
func (a *AppManagement) BackupDestinationRuns(ctx echo.Context, name codegen.BackupDestinationName) error {
	composeApps, err := service.MyService.Compose().List(ctx.Request().Context())
	if err != nil {
		return backupError(ctx, err)
	}
	installed := map[string]bool{service.SystemBackupName: true, service.FilesBackupName: true}
	for appName := range composeApps {
		installed[appName] = true
	}

	held, err := service.DestinationContents(ctx.Request().Context(), restic.NewRouter(), string(name), installed)
	if err != nil {
		return backupError(ctx, err)
	}

	visible := visibleFilter(ctx)
	out := make([]codegen.BackupHeldApp, 0, len(held))
	for _, app := range held {
		if !visible(app.App) {
			continue
		}
		out = append(out, codegen.BackupHeldApp{App: app.App, Installed: app.Installed, Stamps: app.Stamps})
	}

	return ctx.JSON(http.StatusOK, codegen.BackupDestinationRunsOK{
		Message: utils.Ptr("OK"), Data: &out,
	})
}

// backupBrowser reads the backups a destination holds; a var so a test can stand in for rclone.
var backupBrowser = func() service.BackupBrowser { return restic.NewRouter() }

// BrowseBackup lists one level inside a backup, to choose what to put back.
func (a *AppManagement) BrowseBackup(ctx echo.Context, name codegen.BackupDestinationName, app codegen.BackupApp, stamp codegen.BackupStamp, params codegen.BrowseBackupParams) error {
	if string(app) == service.SystemBackupName {
		return backupBadRequest(ctx, service.ErrRestoreBoxInParts)
	}
	// the names of the files of the box: the owner's
	// whatever its case: a destination that ignores case finds the folder under any of them
	if service.ReservedBackupName(string(app)) && !isOwner(ctx) {
		return forbidden(ctx)
	}

	rel := ""
	if params.Path != nil {
		rel = *params.Path
	}

	files, err := service.BrowseBackup(ctx.Request().Context(), backupBrowser(), string(name), askAs(ctx, string(app)), string(stamp), rel)
	err = asked(string(app), err)
	if err != nil {
		if errors.Is(err, service.ErrBackupPathOutside) || errors.Is(err, service.ErrBackupPathNotHeld) {
			return backupBadRequest(ctx, err)
		}

		return backupError(ctx, err)
	}

	// the chosen files say where each copy came from: binds/1 alone says nothing
	var targets map[string]string
	if string(app) == service.FilesBackupName {
		if targets, err = service.BackupTargets(ctx.Request().Context(), backupBrowser(), string(name), string(app), string(stamp)); err != nil {
			return backupError(ctx, err)
		}
	}

	out := make([]codegen.BackupFile, 0, len(files))
	for _, file := range files {
		item := codegen.BackupFile{Name: file.Name, Directory: file.Directory, Size: file.Size}
		if !file.Modified.IsZero() {
			modified := file.Modified
			item.Modified = &modified
		}
		if target, ok := targets[strings.TrimPrefix(path.Join(rel, file.Name), "/")]; ok {
			item.Target = &target
		}
		out = append(out, item)
	}

	return ctx.JSON(http.StatusOK, codegen.BackupFilesOK{Message: utils.Ptr("OK"), Data: &out})
}

// BackupSystem backs the box itself up, in the background.
func (a *AppManagement) BackupSystem(ctx echo.Context) error {
	var request codegen.SystemBackupRequest
	if err := ctx.Bind(&request); err != nil {
		return backupBadRequest(ctx, err)
	}
	if request.Destination == "" {
		message := "a backup needs a destination"
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	holdStill := true
	if request.HoldStill != nil {
		holdStill = *request.HoldStill
	}
	stamp := time.Now().UTC().Format(stampLayout)
	backgroundCtx := common.WithProperties(context.Background(), PropertiesFromQueryParams(ctx))

	go func() {
		manifest, err := service.SystemBackupOnDemand(backgroundCtx, restic.NewRouter(), service.Systemd(), service.SystemBackupOptions{
			Destination: request.Destination, Stamp: stamp, HoldStill: holdStill,
		})
		if err != nil {
			logger.Error("backup of the box failed", zap.Error(err), zap.String("destination", request.Destination), zap.String("stamp", stamp))
			return
		}
		logger.Info("backup of the box finished", zap.String("destination", request.Destination), zap.String("stamp", stamp),
			zap.Int("copied", len(manifest.Operations)), zap.Int("skipped", len(manifest.Skipped)))
	}()

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("backing this box up to `%s` as `%s`", request.Destination, stamp)),
	})
}

// BackupFiles backs the chosen files and folders up, in the background. Owner only.
func (a *AppManagement) BackupFiles(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	var request codegen.FilesBackupRequest
	if err := ctx.Bind(&request); err != nil {
		return backupBadRequest(ctx, err)
	}
	if request.Destination == "" {
		return backupBadRequest(ctx, errors.New("a backup needs a destination"))
	}
	// said now rather than from the background, where only the run log would hear it
	paths, err := service.FilesBackupPaths()
	if err != nil {
		return backupError(ctx, err)
	}
	if len(paths) == 0 {
		return backupBadRequest(ctx, service.ErrNoFilesChosen)
	}

	stamp := time.Now().UTC().Format(stampLayout)
	backgroundCtx := common.WithProperties(context.Background(), PropertiesFromQueryParams(ctx))
	go func() {
		manifest, err := service.FilesBackupOnDemand(backgroundCtx, restic.NewRouter(), service.FilesBackupOptions{
			Destination: request.Destination, Stamp: stamp,
		})
		if err != nil {
			logger.Error("backup of the chosen files failed", zap.Error(err), zap.String("destination", request.Destination), zap.String("stamp", stamp))
			return
		}
		logger.Info("backup of the chosen files finished", zap.String("destination", request.Destination), zap.String("stamp", stamp),
			zap.Int("copied", len(manifest.Operations)), zap.Int("skipped", len(manifest.Skipped)))
	}()

	return ctx.JSON(http.StatusOK, codegen.BaseResponse{
		Message: utils.Ptr(fmt.Sprintf("backing the chosen files up to `%s` as `%s`", request.Destination, stamp)),
	})
}

// BackupExtraPaths lists the files and folders chosen to back up. Owner only.
func (a *AppManagement) BackupExtraPaths(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	paths, err := service.FilesBackupPaths()
	if err != nil {
		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BackupExtraPathsOK{Data: &codegen.BackupExtraPaths{Paths: paths}})
}

// SetBackupExtraPaths replaces them. Owner only, read strictly as the exclusions are.
func (a *AppManagement) SetBackupExtraPaths(ctx echo.Context) error {
	if !isOwner(ctx) {
		return forbidden(ctx)
	}
	var body struct {
		Paths *[]string `json:"paths"`
	}
	decoder := json.NewDecoder(ctx.Request().Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&body)
	if err == nil && decoder.Decode(&struct{}{}) != io.EOF {
		err = errors.New("trailing data")
	}
	if err != nil || body.Paths == nil {
		return backupBadRequest(ctx, errors.New("the files to back up are JSON with paths, a list of full paths"))
	}

	err = service.SetFilesBackupPaths(*body.Paths)
	if errors.Is(err, service.ErrInvalidFilesPath) || errors.Is(err, service.ErrFilesTooBig) {
		return backupBadRequest(ctx, err)
	}
	if err != nil {
		return backupError(ctx, err)
	}

	return a.BackupExtraPaths(ctx)
}

// BackupSignIn starts a sign-in to a cloud drive and returns the address to open.
func (a *AppManagement) BackupSignIn(ctx echo.Context) error {
	var spec codegen.BackupSignInSpec
	if err := ctx.Bind(&spec); err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	var clientID, clientSecret string
	if spec.ClientId != nil {
		clientID = *spec.ClientId
	}
	if spec.ClientSecret != nil {
		clientSecret = *spec.ClientSecret
	}
	address, err := rclone.SignInWithClient(string(spec.Backend), clientID, clientSecret)
	if err != nil {
		return signInError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BackupSignInOK{
		Message: utils.Ptr("OK"),
		Data:    &codegen.BackupSignInLink{Url: &address},
	})
}

// BackupSignInFinish trades the page the provider redirected to for a token.
func (a *AppManagement) BackupSignInFinish(ctx echo.Context) error {
	var spec codegen.BackupSignInFinishSpec
	if err := ctx.Bind(&spec); err != nil {
		message := err.Error()
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	token, parameters, err := rclone.CompleteSignIn(spec.Redirected)
	if err != nil {
		return signInError(ctx, err)
	}

	data := &codegen.BackupSignInToken{Token: &token}
	if parameters != nil {
		data.Parameters = &parameters
	}

	return ctx.JSON(http.StatusOK, codegen.BackupSignInFinishOK{
		Message: utils.Ptr("OK"),
		Data:    data,
	})
}

// signInError answers a mistake in what was sent as a bad request, and anything
// else -- rclone missing, rclone failing -- as the box's own error.
func signInError(ctx echo.Context, err error) error {
	var bad rclone.BadSignIn
	if errors.As(err, &bad) {
		message := err.Error()
		return ctx.JSON(http.StatusBadRequest, codegen.ResponseBadRequest{Message: &message})
	}

	return backupError(ctx, err)
}

// BackupVerificationSchedule says when the newest backups are read back by themselves.
func (a *AppManagement) BackupVerificationSchedule(ctx echo.Context) error {
	v, err := service.GetVerificationSchedule()
	if err != nil {
		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BackupVerificationScheduleOK{Data: verificationScheduleOut(v)})
}

// SetBackupVerificationSchedule saves it. The body is read strictly: a misspelt field would
// otherwise save a default nobody chose. A last_run sent is the box's to keep and is ignored.
func (a *AppManagement) SetBackupVerificationSchedule(ctx echo.Context) error {
	var body struct {
		Enabled   *bool           `json:"enabled"`
		EveryDays *int            `json:"every_days"`
		At        *string         `json:"at"`
		LastRun   json.RawMessage `json:"last_run"`
	}
	decoder := json.NewDecoder(ctx.Request().Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&body)
	if err == nil && decoder.Decode(&struct{}{}) != io.EOF {
		err = errors.New("trailing data")
	}
	if err != nil || body.Enabled == nil || body.EveryDays == nil || body.At == nil {
		return backupBadRequest(ctx, errors.New("a verification schedule is JSON with enabled, every_days and at"))
	}

	err = service.SetVerificationSchedule(service.VerificationSchedule{Enabled: *body.Enabled, EveryDays: *body.EveryDays, At: *body.At})
	if errors.Is(err, service.ErrInvalidVerificationSchedule) {
		return backupBadRequest(ctx, err)
	}
	if err != nil {
		return backupError(ctx, err)
	}

	return a.BackupVerificationSchedule(ctx)
}

func verificationScheduleOut(v service.VerificationSchedule) *codegen.BackupVerificationSchedule {
	out := &codegen.BackupVerificationSchedule{Enabled: v.Enabled, EveryDays: v.EveryDays, At: v.At}
	if !v.LastRun.IsZero() {
		out.LastRun = &v.LastRun
	}

	return out
}

// BackupExclusions lists the folders no backup of an app copies.
func (a *AppManagement) BackupExclusions(ctx echo.Context) error {
	paths, err := service.BackupExclusions()
	if err != nil {
		return backupError(ctx, err)
	}

	return ctx.JSON(http.StatusOK, codegen.BackupExclusionsOK{Data: &codegen.BackupExclusions{Paths: paths}})
}

// SetBackupExclusions replaces them. The body is read strictly: a misspelt field would
// otherwise save an empty list, and the next backup would copy what had been left out.
func (a *AppManagement) SetBackupExclusions(ctx echo.Context) error {
	var body struct {
		Paths *[]string `json:"paths"`
	}
	decoder := json.NewDecoder(ctx.Request().Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&body)
	if err == nil && decoder.Decode(&struct{}{}) != io.EOF {
		err = errors.New("trailing data")
	}
	if err != nil || body.Paths == nil {
		return backupBadRequest(ctx, errors.New("backup exclusions are JSON with paths, a list of full paths"))
	}

	err = service.SetBackupExclusions(*body.Paths)
	if errors.Is(err, service.ErrInvalidBackupExclusion) {
		return backupBadRequest(ctx, err)
	}
	if err != nil {
		return backupError(ctx, err)
	}

	return a.BackupExclusions(ctx)
}

// only is the names keep says yes to.
func only(names []string, keep func(string) bool) []string {
	kept := []string{}
	for _, name := range names {
		if keep(name) {
			kept = append(kept, name)
		}
	}

	return kept
}

// BackupStopWith lists, by app, the apps stopped along with it for its copy.
func (a *AppManagement) BackupStopWith(ctx echo.Context) error {
	links, err := service.BackupStopWith()
	if err != nil {
		return backupError(ctx, err)
	}

	visible := visibleFilter(ctx)
	out := map[string][]string{}
	for app, others := range links {
		if others = only(others, visible); visible(app) && len(others) > 0 {
			out[app] = others
		}
	}

	return ctx.JSON(http.StatusOK, codegen.BackupStopWithOK{Data: &codegen.BackupStopWith{Links: out}})
}

// SetBackupStopWith replaces them. Read strictly, as the exclusions are.
func (a *AppManagement) SetBackupStopWith(ctx echo.Context) error {
	var body struct {
		Links *map[string][]string `json:"links"`
	}
	decoder := json.NewDecoder(ctx.Request().Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&body)
	if err == nil && decoder.Decode(&struct{}{}) != io.EOF {
		err = errors.New("trailing data")
	}
	if err != nil || body.Links == nil {
		return backupBadRequest(ctx, errors.New("linked apps are JSON with links, a list of apps by app"))
	}

	err = service.SetBackupStopWith(*body.Links)
	if errors.Is(err, service.ErrInvalidBackupStopWith) {
		return backupBadRequest(ctx, err)
	}
	if err != nil {
		return backupError(ctx, err)
	}

	return a.BackupStopWith(ctx)
}
