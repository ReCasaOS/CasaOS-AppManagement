package service

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/config"
	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/engine"
	"github.com/ReCasaOS/CasaOS-Common/utils/file"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"github.com/docker/compose/v5/pkg/api"
	"go.uber.org/zap"
)

const (
	defaultStorageMountPoint = "/DATA"
	procMountsPath           = "/proc/mounts"
	stoppedAppsDirName       = "stopped-apps"
	storageWaitWindow        = 30 * time.Minute
)

// When AppManagement starts, containers that depend on the default storage
// (the /DATA mergerfs mount) may already have failed to start, because
// docker starts them before the storage is mounted. Until /DATA shows up
// (or the wait window expires), a periodic sweep starts those abandoned
// apps again. Apps the user explicitly stopped are never restarted.

// isMergerFSLiveMount reports whether mountPoint is currently mounted as
// mergerfs, based on the contents of a /proc/mounts-like file.
func isMergerFSLiveMount(mountsFilePath, mountPoint string) bool {
	mountsFile, err := os.Open(mountsFilePath)
	if err != nil {
		return false
	}
	defer mountsFile.Close()

	scanner := bufio.NewScanner(mountsFile)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 3 && fields[1] == mountPoint && fields[2] == "fuse.mergerfs" {
			return true
		}
	}
	return false
}

func stoppedAppsDir() string {
	return filepath.Join(config.CommonInfo.RuntimePath, stoppedAppsDirName)
}

func stoppedAppMarkerPath(appName string) string {
	return filepath.Join(stoppedAppsDir(), appName)
}

// markAppStopped records that the user explicitly stopped the app, so that
// automatic recovery does not start it again.
func markAppStopped(appName string) {
	if err := file.IsNotExistMkDir(stoppedAppsDir()); err != nil {
		logger.Error("failed to create stopped apps dir", zap.Error(err))
		return
	}
	if err := file.CreateFileAndWriteContent(stoppedAppMarkerPath(appName), ""); err != nil {
		logger.Error("failed to record app stopped by user", zap.Error(err), zap.String("name", appName))
	}
}

func clearAppStopped(appName string) {
	if err := os.Remove(stoppedAppMarkerPath(appName)); err != nil && !os.IsNotExist(err) {
		logger.Error("failed to clear stopped app marker", zap.Error(err), zap.String("name", appName))
	}
}

func isAppStoppedByUser(appName string) bool {
	_, err := os.Stat(stoppedAppMarkerPath(appName))
	return err == nil
}

func (s *ComposeService) containerStates(ctx context.Context, projectName string) ([]string, error) {
	apiService, dockerClient, err := apiService(EngineOf(projectName))
	if err != nil {
		return nil, err
	}
	defer dockerClient.Close()

	summaries, err := apiService.Ps(ctx, projectName, api.PsOptions{All: true})
	if err != nil {
		return nil, err
	}

	states := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		states = append(states, string(summary.State))
	}

	return states, nil
}

// RecoverAppsWaitingForStorage starts compose apps that were abandoned
// because the default storage was not ready when they first tried to start.
// It is meant to be called periodically after service startup; it stops
// acting once the recovery pass has run or the wait window has expired.
func (s *ComposeService) RecoverAppsWaitingForStorage(ctx context.Context) {
	if s._recoveryDone.Load() {
		return
	}

	if time.Since(s._recoveryStartedAt) > storageWaitWindow {
		s._recoveryDone.Store(true)
		return
	}

	if !isMergerFSLiveMount(procMountsPath, defaultStorageMountPoint) {
		return
	}

	s.recoverStorageBlockedApps(ctx)
}

// recoveryContainerStates is a variable so tests need no Docker socket.
var recoveryContainerStates = (*ComposeService).containerStates

// recoverStorageBlockedApps is the storage pass once /DATA is up. It holds recoveryMu while it
// lists the apps and hands each its start, so the GPU pass never runs inside this loop. The starts
// themselves run on after it (SetStatus returns at once): what keeps the GPU pass from starting an
// app a second time is the markGPUAttempt made before each start.
func (s *ComposeService) recoverStorageBlockedApps(ctx context.Context) {
	s.recoveryMu.Lock()
	defer s.recoveryMu.Unlock()
	// an overlapping tick that waited for the lock finds the pass already done
	if s._recoveryDone.Load() {
		return
	}
	s._recoveryDone.Store(true)

	apps, err := gpuRecoveryList(ctx, s)
	if err != nil {
		logger.Error("failed to list compose apps for recovery", zap.Error(err))
		return
	}

	for name, app := range apps {
		// Podman starts nothing by itself: StartPodmanAppsAfterBoot does, and tries again by itself
		if isAppStoppedByUser(name) || app.engine() == engine.Podman {
			continue
		}

		states, err := recoveryContainerStates(s, ctx, app.Name)
		if err != nil {
			logger.Error("failed to get container states", zap.Error(err), zap.String("name", name))
			continue
		}

		// only recover apps whose containers were started at least once and
		// are all exited now; "created" containers were never started, e.g.
		// because the installation failed
		if len(states) == 0 {
			continue
		}
		abandoned := true
		for _, state := range states {
			if state != "exited" {
				abandoned = false
				break
			}
		}
		if !abandoned {
			continue
		}

		logger.Info("starting app that was blocked by storage", zap.String("name", name))
		// the GPU pass must not start it a second time while this start is under way
		if app.wantsGPU() {
			s.markGPUAttempt(name)
		}
		if err := gpuRecoveryStart(ctx, app); err != nil {
			logger.Error("failed to start app during recovery", zap.Error(err), zap.String("name", name))
		}
	}
}
