package service

import (
	"bytes"
	"context"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"
)

// Bringing an app back when the process that updated it, or put its copy back, did not live to
// finish: a power cut, a kill, an upgrade of the service. The app is stopped, maybe half put back,
// and nothing on the box is looking. So where the flow stands is written down before the app is
// stopped, and erased once the flow ends either way; a note still there at startup is acted on.
// A note is kept beside the copies' checksums, outside /DATA.

const (
	// the copy is being taken: the app's files are noted as they were before the update
	notePhaseCopy = "copy"
	// the copy is complete, the new version is being applied
	notePhaseUpdate = "update"
	// the copy is being put back, by a go-back or after a failed update
	notePhasePutBack = "putback"
)

type interruptedNote struct {
	App   string    `json:"app"`
	Phase string    `json:"phase"`
	Since time.Time `json:"since"`
	// the app's compose files, to load it
	ComposeFiles []string `json:"compose_files"`
	// copy: the compose files and .env as they were before the update, by path; nil when there was none
	Files map[string][]byte `json:"files,omitempty"`
	// copy: the image each service ran before the update
	Images map[string]string `json:"images,omitempty"`
}

func interruptedNotePath(app string) string {
	return filepath.Join(BeforeUpdateSumRoot, app+".interrupted")
}

// writeInterruptedNote puts the note in place whole: written aside, synced, then renamed.
func writeInterruptedNote(n interruptedNote) error {
	if n.Since.IsZero() {
		n.Since = time.Now()
	}
	text, err := stdjson.Marshal(n)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(BeforeUpdateSumRoot, 0o700); err != nil {
		return err
	}
	tmp := interruptedNotePath(n.App) + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(text)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(tmp)
		return err
	}

	return os.Rename(tmp, interruptedNotePath(n.App))
}

// readInterruptedNote is the app's note, nil when there is none.
func readInterruptedNote(app string) (*interruptedNote, error) {
	text, err := os.ReadFile(interruptedNotePath(app))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var n interruptedNote
	if err := stdjson.Unmarshal(text, &n); err != nil {
		return nil, err
	}

	return &n, nil
}

func forgetInterruptedNote(app string) {
	if err := os.Remove(interruptedNotePath(app)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.Error("could not erase the note of an update or go-back that ended", zap.Error(err), zap.String("app", app))
	}
}

// noteInterrupted writes where the app's update or go-back stands. A note that cannot be written
// does not stop the flow: what it lacks is only the recovery after a power cut.
func (a *ComposeApp) noteInterrupted(phase string, files map[string][]byte, images map[string]string) {
	n := interruptedNote{App: a.Name, Phase: phase, ComposeFiles: a.ComposeFiles, Files: files, Images: images}
	if err := writeInterruptedNote(n); err != nil {
		logger.Error("could not write down where the app's update stands", zap.Error(err), zap.String("app", a.Name), zap.String("phase", phase))
	}
}

// filesBeforeUpdate are the app's compose files and .env as they are now, before an update
// writes its own: nil for one that is not there.
func (a *ComposeApp) filesBeforeUpdate() (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, p := range append(append([]string{}, a.ComposeFiles...), a.EnvFile()) {
		text, err := os.ReadFile(p)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		files[p] = text
	}

	return files, nil
}

// RecoverInterruptedUpdates brings back, once at startup, the apps an update or a go-back left
// stopped: before the copies are swept (it needs the copy) and before the nights and the routes.
// A recovery that fails keeps the note: the next start tries again.
func RecoverInterruptedUpdates(ctx context.Context) {
	entries, err := os.ReadDir(BeforeUpdateSumRoot)
	if err != nil {
		return
	}
	apps := []string{}
	for _, e := range entries {
		if app, ok := strings.CutSuffix(e.Name(), ".interrupted"); ok {
			apps = append(apps, app)
		}
	}
	sort.Strings(apps)

	for _, app := range apps {
		n, err := readInterruptedNote(app)
		if err != nil || n == nil || n.App != app {
			logger.Error("the note of an interrupted update cannot be read", zap.Error(err), zap.String("app", app))
			continue
		}
		logger.Error("an update or a go-back of the app did not finish; bringing it back",
			zap.String("app", app), zap.String("phase", n.Phase), zap.Time("since", n.Since))
		if err := recoverInterrupted(ctx, *n); err != nil {
			logger.Error("the app could not be brought back after an interrupted update; tried again at the next start",
				zap.Error(err), zap.String("app", app), zap.String("phase", n.Phase))
			continue
		}
		forgetInterruptedNote(app)
	}
}

func recoverInterrupted(ctx context.Context, n interruptedNote) error {
	// claimed as an update is, while it runs
	end, err := Begin(n.App, "update")
	if err != nil {
		return err
	}
	defer end()
	service, cli, err := applyDocker()
	if err != nil {
		return err
	}
	defer cli.Close()
	load := func() (*ComposeApp, error) {
		return LoadComposeAppFromConfigFile(n.App, strings.Join(n.ComposeFiles, ","))
	}

	switch n.Phase {
	case notePhaseCopy:
		// the files as they were before the update; the data was never touched
		for p, text := range n.Files {
			if err := putFileBack(p, text); err != nil {
				return err
			}
		}
		a, err := load()
		if err != nil {
			return err
		}
		pointTagsBack(ctx, cli, n.App, imagesByTag(a, n.Images))
		if err := a.up(ctx, service, true); err != nil {
			return err
		}
		// the copy never completed: the sweep would remove it too
		if root, err := openDirNoLink(BeforeUpdateRoot, 0); err == nil {
			_ = removeAllAt(root, n.App+".new")
			unix.Close(root)
		}
		RecordAppEvent(n.App, "brought-back-after-interrupted-update", "", "", "brought back after an interrupted update")
	case notePhaseUpdate:
		// whether the new version already wrote to its data cannot be told: it starts as it is,
		// and the owner can still go back
		a, err := load()
		if err != nil {
			return err
		}
		if err := a.up(ctx, service, true); err != nil {
			return err
		}
		RecordAppEvent(n.App, "brought-back-after-interrupted-update", "", "", "brought back after an interrupted update")
	case notePhasePutBack:
		m, err := readCheckedBeforeUpdateCopy(n.App)
		if err == nil && m == nil {
			err = ErrNoCopyBeforeUpdate
		}
		if err != nil {
			return fmt.Errorf("the put back is not run again: %w", err)
		}
		a, err := load()
		if err != nil {
			return err
		}
		if err := service.Stop(ctx, n.App, api.StopOptions{}); err != nil {
			return err
		}
		if err := putBeforeUpdateDataBack(ctx, a, *m); err != nil {
			return err
		}
		old, err := load()
		if err != nil {
			return err
		}
		pointTagsBack(ctx, cli, n.App, imagesByTag(old, m.Images))
		if err := old.up(ctx, service, true); err != nil {
			return err
		}
		RecordAppEvent(n.App, "brought-back-after-interrupted-go-back", m.To, m.From, "brought back after an interrupted go-back")
	default:
		return fmt.Errorf("a note of a phase that does not exist: %q", n.Phase)
	}

	return nil
}

// putFileBack makes p hold text, or removes it when text is nil; a file already right is left.
func putFileBack(p string, text []byte) error {
	now, err := os.ReadFile(p)
	if text == nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return os.Remove(p)
	}
	if err == nil && bytes.Equal(now, text) {
		return nil
	}

	return os.WriteFile(p, text, 0o600)
}
