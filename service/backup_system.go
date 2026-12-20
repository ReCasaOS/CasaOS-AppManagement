package service

import (
	"context"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/appdata"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// Backing up the box itself.
//
// Apps can be put back on a machine that has nothing. The machine's own state
// could not: its users, its shares and their accounts, its schedules, the
// destinations it sends backups to. This is that state, treated as one more
// thing a destination can hold, under a name no app is likely to take.

// SystemBackupName is the app name the box's own backups are filed under.
const SystemBackupName = "casaos-system"

// systemPaths is what the box is, apart from its apps. Each is an entry the
// plan treats like a bind mount: a folder or a file on this host, put back at
// the same place. Absent ones are skipped with the reason, not planned.
var systemPaths = []string{
	"/etc/casaos",
	"/etc/samba/smb.casa.conf",
	"/var/lib/casaos/db",
	"/var/lib/casaos/conf",
	rcloneConfigPath,
	// the dashboard's API widgets, with the keys they call their APIs with; the
	// core names this file in pkg/apiwidgets (ConfigFile), and the two must agree
	apiWidgetsPath,
	// the addresses the box watches; the core names this file in pkg/monitors
	// (ConfigFile), and the two must agree
	monitorsPath,
	// the logins of the private registries, in Docker's own config for root: the file
	// `docker login` writes and pkg/docker reads (loginFile). The whole file goes back.
	dockerConfigPath,
	tailscaleStatePath,
	// the tokens the MCP module gave to the assistants of the accounts: without them every
	// assistant is to be connected again. The module names the file in its main.go.
	mcpTokensPath,
	// the copy the VM module keeps of its definitions: see backup_vms.go
	vmDefinitionsPath,
}

const (
	rcloneConfigPath = "/root/.config/rclone/rclone.conf"
	apiWidgetsPath   = "/var/lib/casaos/api_widgets.json"
	monitorsPath     = "/var/lib/casaos/monitors.json"
	dockerConfigPath = "/root/.docker/config.json"
	mcpTokensPath    = "/var/lib/casaos-mcp/tokens.json"
	// mcpUnit holds the tokens in memory and writes them back: they are not replaced under it
	mcpUnit = "casaos-mcp.service"
)

// tailscaleStatePath is the file tailscaled keeps its node key in: Tailscale's own unit file,
// the same in its .deb and its .rpm packages (read from tailscale 1.106.4 on Debian 13 and
// Fedora 42), starts the daemon with --state=/var/lib/tailscale/tailscaled.state.
var tailscaleStatePath = "/var/lib/tailscale/tailscaled.state"

// systemSecretFiles hold keys, at paths that do not follow the data folder. A
// destination does not always give a file back with the mode it had, so a restore
// that cannot leave these to root only fails and says so. A watched address may
// carry a key in its query.
var systemSecretFiles = []string{rcloneConfigPath, apiWidgetsPath, monitorsPath, dockerConfigPath, tailscaleStatePath, mcpTokensPath}

// systemUnits are the services that hold the files above open. Stopped for the
// copy in both directions -- sqlite files copied under a running writer are the
// same bad backup a database in a container would be -- and started again
// after. Not app-management, which is doing the copying, nor the gateway or
// the bus, which hold none of them.
var systemUnits = []string{"casaos", "casaos-user-service", "casaos-local-storage"}

// rcloneUnit holds the one file a restore changes under the daemon's feet.
const rcloneUnit = "rclone"

// gatewayUnit serves the certificates a restore may have replaced. In practice
// only the certificates and keys under tls/ live in the data folder: the routes,
// the hosts and the guard's configuration are in the gateway's runtime path.
const gatewayUnit = "casaos-gateway"

// servedByGateway is whether a restored target is the gateway's (the certificates
// and keys under tls/, and whatever it keeps in its own folder), so that it must
// be restarted.
func servedByGateway(target string) bool {
	for _, folder := range []string{"tls", "gateway"} {
		if dir := path.Join(systemDataRoot, folder); target == dir || strings.HasPrefix(target, dir+"/") {
			return true
		}
	}

	return false
}

// unitControl starts and stops services; a seam so a test does not touch systemd.
type unitControl interface {
	Stop(unit string) error
	Start(unit string) error
	Restart(unit string) error
	// Active and Enabled are whether the unit runs, and whether it starts at boot
	Active(unit string) bool
	Enabled(unit string) bool
	Enable(unit string) error
}

type systemdControl struct{}

func (systemdControl) Stop(unit string) error  { return exec.Command("systemctl", "stop", unit).Run() }
func (systemdControl) Start(unit string) error { return exec.Command("systemctl", "start", unit).Run() }
func (systemdControl) Restart(unit string) error {
	return exec.Command("systemctl", "restart", unit).Run()
}

func (systemdControl) Active(unit string) bool {
	return exec.Command("systemctl", "is-active", "--quiet", unit).Run() == nil
}

// enabledWord is what the word `systemctl is-enabled` prints says about the unit: only one that
// is plainly disabled is one nobody set up, anything else (masked, static, an answer that is not
// there) is left alone
func enabledWord(word string) bool { return word != "disabled" }

func (systemdControl) Enabled(unit string) bool {
	// the exit code is not read: the word is
	out, _ := exec.Command("systemctl", "is-enabled", unit).Output()

	return enabledWord(strings.TrimSpace(string(out)))
}

func (systemdControl) Enable(unit string) error {
	return exec.Command("systemctl", "enable", unit).Run()
}

// Systemd is the real thing.
func Systemd() unitControl { return systemdControl{} }

// systemBackupPaths is systemPaths, the backup schedules, the folders left out of backups and
// the verification schedule, whose files are variables (the schedules' follows the data path),
// so they are read at the moment of the backup, not fixed.
func systemBackupPaths() []string {
	return append(slices.Clone(systemPaths), BackupSchedulePath, BackupExclusionsPath, VerificationSchedulePath)
}

// isSymlink is whether p is a symbolic link on this box; a seam so a test needs no
// real filesystem. A path that does not exist is not one.
var isSymlink = func(p string) bool {
	info, err := os.Lstat(p)

	return err == nil && info.Mode()&os.ModeSymlink != 0
}

// underSymlink is whether target, below the data folder, is a symbolic link or has
// one for a parent: the copy would write where the link leads, outside the box.
func underSymlink(target string) bool {
	root := path.Clean(systemDataRoot)
	rel, under := strings.CutPrefix(target, root+"/")
	if !under {
		return false
	}
	p := root
	for _, part := range strings.Split(rel, "/") {
		p = path.Join(p, part)
		if isSymlink(p) {
			return true
		}
	}

	return false
}

// tightened is whether a restored target holds a secret the copy may have
// recreated with the default modes: the data folder (the keys of tls/ and fleet/)
// and the secret files, wherever the data folder is.
func tightened(target string) bool {
	return slices.Contains(systemSecretFiles, target) || strings.HasPrefix(target, path.Clean(systemDataRoot)+"/")
}

// tightenRestored takes the group and other permissions off p and all it holds.
// p itself may be a link (root's rclone.conf kept elsewhere): the copy wrote
// through it, so what it leads to is tightened. A link below p is not followed.
// It goes on past a failure and returns the first.
var tightenRestored = func(p string) error {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	var first error
	_ = filepath.WalkDir(p, func(q string, d iofs.DirEntry, err error) error {
		if err == nil && d.Type()&os.ModeSymlink == 0 {
			var info iofs.FileInfo
			if info, err = d.Info(); err == nil && info.Mode().Perm()&0o077 != 0 {
				err = os.Chmod(q, info.Mode().Perm()&^0o077)
			}
		}
		if err != nil && first == nil {
			first = err
		}

		return nil
	})

	return first
}

// makeRestoredFolder makes a folder the backup holds nothing of, when the box
// does not have it. A variable so a test makes none on the machine it runs on.
var makeRestoredFolder = func(p string) error { return os.MkdirAll(p, 0o755) }

func pathExists(p string) bool {
	_, err := os.Stat(p)

	return err == nil
}

// PlanSystemBackup is the plan for the box, worked out from what is here now.
func PlanSystemBackup(fs systemFS) (BackupManifest, error) {
	entries, err := SystemBackupInventory(fs)
	if err != nil {
		return BackupManifest{}, err
	}
	manifest := PlanBackup(SystemBackupName, entries, nil)
	manifest.MarkBindFiles(func(p string) bool {
		info, err := os.Stat(p)

		return err == nil && info.Mode().IsRegular()
	})

	return manifest, nil
}

// SystemBackupOptions is one backup of the box.
type SystemBackupOptions struct {
	Destination string
	Stamp       string
	// HoldStill stops the services that hold the files open for the copy.
	HoldStill bool
}

// RunSystemBackup copies the box's own state to a destination.
func RunSystemBackup(ctx context.Context, copier BackupCopier, units unitControl, opts SystemBackupOptions) (BackupManifest, error) {
	if opts.Destination == "" {
		return BackupManifest{}, errors.New("a backup needs a destination")
	}
	if opts.Stamp == "" {
		return BackupManifest{}, errors.New("a backup needs a name to file it under")
	}

	// a clone's restore may leave the other box's database where this box's is
	if keptPending() {
		return BackupManifest{}, ErrKeptPending
	}

	// before anything is stopped: a box that cannot be read is no backup
	manifest, err := PlanSystemBackup(realSystemFS())
	if err != nil {
		return BackupManifest{}, err
	}

	release, err := claimStamp(SystemBackupName, opts.Destination, opts.Stamp)
	if err != nil {
		return BackupManifest{}, err
	}
	defer release()

	// it holds services, never an app, so Begin does not see it: see markInProgress
	defer markInProgress(SystemBackupName, "backup")()

	ctx = backupEventContext(ctx, &ComposeApp{Name: SystemBackupName}, opts.Destination, opts.Stamp, "backup")
	ctx, endLive := beginLive(ctx, SystemBackupName, opts.Destination, opts.Stamp)
	defer endLive()
	publishBackupBegin(ctx)

	manifest.ContainersStopped = opts.HoldStill
	tracked := newTrackedCopier(copier, opts.Destination, SystemBackupName, opts.Stamp)

	err = func() error {
		if opts.HoldStill {
			release, err := holdUnits(units, systemUnits)
			defer release()
			if err != nil {
				return err
			}
		}

		return copyPlan(ctx, &manifest, tracked, opts.Destination, RootFor(SystemBackupName, opts.Stamp))
	}()
	err = stoppedFromInterface(ctx, err)
	if err != nil {
		publishBackupError(ctx, err)
		discardFailedRun(tracked)
		return manifest, err
	}
	publishBackupEnd(ctx)

	return manifest, nil
}

// holdUnits stops units in order and returns what starts them again in reverse,
// every one attempted, the way holdApp does for containers.
func holdUnits(units unitControl, names []string) (release func(), err error) {
	stopped := []string{}
	release = func() {
		for i := len(stopped) - 1; i >= 0; i-- {
			if err := units.Start(stopped[i]); err != nil {
				logger.Error("a service did not start again after the copy", zap.Error(err), zap.String("unit", stopped[i]))
			}
		}
	}

	for _, name := range names {
		if err := units.Stop(name); err != nil {
			return release, fmt.Errorf("could not stop %s, so the copy did not run: %w", name, err)
		}
		stopped = append(stopped, name)
	}

	return release, nil
}

// startUnitsAfterPutBack starts the units of a box restore, in reverse. When this box's own
// files could not be put back (putBackErr), local-storage stays down: it must never run on
// the other box's database.
// restartStorage restarts local-storage instead: a stop that failed left it running on files it
// already has open.
func startUnitsAfterPutBack(units unitControl, putBackErr error, restartStorage bool) {
	if putBackErr != nil {
		logger.Error("this box's own files could not be put back: its storage stays stopped", zap.Error(putBackErr))
	}
	for i := len(systemUnits) - 1; i >= 0; i-- {
		if putBackErr != nil && systemUnits[i] == "casaos-local-storage" {
			continue
		}
		start := units.Start
		if restartStorage && systemUnits[i] == "casaos-local-storage" {
			start = units.Restart
		}
		if err := start(systemUnits[i]); err != nil {
			logger.Error("a service did not start again after the copy", zap.Error(err), zap.String("unit", systemUnits[i]))
		}
	}
}

// SystemBackupOnDemand runs one backup of the box and records it.
func SystemBackupOnDemand(ctx context.Context, copier BackupCopier, units unitControl, opts SystemBackupOptions) (BackupManifest, error) {
	record := BackupRunRecord{
		App: SystemBackupName, Destination: opts.Destination, Stamp: opts.Stamp,
		StartedAt: time.Now(), Scheduled: false, ContainersStopped: opts.HoldStill,
	}

	manifest, err := RunSystemBackup(ctx, copier, units, opts)
	finishBackupRecord(&record, manifest, err)

	return manifest, err
}

// SystemRestoreOptions is one restore of the box.
type SystemRestoreOptions struct {
	Destination string
	Stamp       string
	// Clone restores this box from another box's backup: its identity and its
	// disks stay its own (see rebuild_clone.go).
	Clone bool
	// Rebuild says the caller installs the backup's modules itself: nothing is noted about them.
	Rebuild bool
}

// systemRestoreMu makes restores of the box run one after the other.
var systemRestoreMu sync.Mutex

// RestoreSystemBackup puts the box's own state back the way the backup had it.
//
// The manifest says what to put back and this box says where it may go: each
// operation is restored to its target, in the manifest's order, provided the
// target is part of the box (systemRestorable) and is not, nor lies under, a
// symbolic link; one that is not, whatever the manifest claims, is written
// nowhere and reported as missing. A folder comes back as a mirror: what the box
// has there and the backup has not is deleted. What came back has its group and
// other permissions taken off (the keys travel with it); a secret file that
// cannot be left to root only fails the restore. The services
// holding the files are stopped for the copy and started again whatever happens;
// rclone is restarted last, after everything has been copied through it, if its
// configuration came back, and then the gateway, if its certificates or its own
// files did.
func RestoreSystemBackup(ctx context.Context, restorer BackupRestorer, units unitControl, opts SystemRestoreOptions) (RestoreReport, error) {
	// one at a time, whoever asks (the route, a rebuild): the folders that hold this box's own
	// files aside while a restore runs (fleet-kept, modules-kept) are shared
	systemRestoreMu.Lock()
	defer systemRestoreMu.Unlock()
	report := RestoreReport{Restored: []BackupOperation{}, Missing: []BackupOperation{}, Skipped: []BackupEntry{}}
	if appdata.ReadSystemPolicy().State != appdata.Legacy {
		return report, errors.New("system restore requires staged verification of the managed directory policy and disk mappings")
	}
	// the VMs this machine had before its copy of the definitions was set aside
	var vmsHere []heldVM
	if opts.Destination == "" {
		return report, ErrRestoreNeedsDestination
	}
	if opts.Stamp == "" {
		return report, ErrRestoreNeedsStamp
	}

	// before anything is stopped or copied: the files set aside are this box's, not to be
	// mixed with a restore that is not the clone's own
	if !opts.Clone && keptPending() {
		return report, ErrKeptPending
	}

	defer markInProgress(SystemBackupName, "restore")()

	root := RootFor(SystemBackupName, opts.Stamp)
	manifest, err := fetchManifest(ctx, restorer, opts.Destination, root)
	if err != nil {
		return report, err
	}
	if manifest.App != SystemBackupName {
		return report, fmt.Errorf("the backup at %s is of `%s`, not of this box", root, manifest.App)
	}
	// A settings archive can describe another machine's placement. It must
	// never enroll this machine or overwrite the live policy as a side effect.
	configRestoreCtx := ctx
	for _, operation := range manifest.Operations {
		if operation.Target == "/etc/casaos" && operation.Directory {
			configRestoreCtx, err = leavingAlone(ctx, restorer, []string{"data-directories.ini"})
			if err != nil {
				return report, err
			}
			break
		}
	}
	report.Skipped = append(report.Skipped, manifest.Skipped...)

	ctx = backupEventContext(ctx, &ComposeApp{Name: SystemBackupName}, opts.Destination, opts.Stamp, "restore")
	publishBackupBegin(ctx)

	rcloneTouched, gatewayTouched, tailscaleBack := false, false, false
	err = func() (result error) {
		release, err := holdUnits(units, systemUnits)
		keptBackFailed := false
		defer func() {
			if keptBackFailed {
				return
			}
			release()
		}()
		if err != nil {
			return err
		}

		// before the units of the box are released, a failed copy later on included: the
		// state is in place, and the box is this node
		defer func() {
			if tailscaleBack {
				report.Notes = append(report.Notes, startTailscale(ctx, units)...)
			}
		}()

		if opts.Clone {
			// the folders around this box's own files come back as mirrors of the other
			// box's: nothing may run on them before those files are back
			if err := keepAside(cloneKeptPaths()); err != nil {
				return err
			}
			// runs before release: on success and on failure alike
			defer func() {
				putErr := putKeptBack()
				if putErr != nil {
					// storage must not start on the other box's database
					keptBackFailed = true
					startUnitsAfterPutBack(units, putErr, false)
				}
				// the id is the other box's to clear, not a reason to fail the restore
				if err := clearTelemetryID(path.Join(systemDataRoot, "telemetry.json")); err != nil {
					logger.Error("the telemetry id of the other box could not be cleared", zap.Error(err))
				}
				result = errors.Join(result, putErr)
			}()
		}

		if !opts.Clone {
			// the mirrors would put the backup's module fiches and VM definitions in place of
			// this machine's: a clone holds the first in its own list and leaves the second out
			vmsHere, _ = vmIndexIn(vmDefinitionsPath)
			if err := keepAsideIn(moduleKeptDir, restoreKeptPaths()); err != nil {
				return err
			}
			// runs before release: no unit reads the fiches of another box
			defer func() {
				putErr := putKeptBackFrom(moduleKeptDir)
				if putErr != nil {
					report.Notes = append(report.Notes, "the modules of this machine could not be put back as they were: restore this box again, or look at the Modules window")
				}
				result = errors.Join(result, putErr)
			}()
		}

		// rclone's configuration last: the copies are read through it, and the one the
		// backup holds may name the destination otherwise, or carry a token since expired
		operations := slices.Clone(manifest.Operations)
		slices.SortStableFunc(operations, func(a, b BackupOperation) int {
			switch {
			case a.Target == rcloneConfigPath && b.Target != rcloneConfigPath:
				return 1
			case b.Target == rcloneConfigPath && a.Target != rcloneConfigPath:
				return -1
			}

			return 0
		})

		for i, operation := range operations {
			if why := cloneLeftOut(operation.Target); opts.Clone && why != "" {
				report.Skipped = append(report.Skipped, BackupEntry{Path: operation.Target, Skip: why})

				continue
			}
			if !systemRestorable(operation.Target) || underSymlink(operation.Target) {
				report.Missing = append(report.Missing, operation)

				continue
			}
			publishBackupProgress(ctx, i, len(manifest.Operations), operation.Destination)

			// this box's path, not the one the manifest's Source names
			operation.Source = operation.Target
			remote := path.Join(root, operation.Destination)
			if operation.Target == mcpTokensPath && units.Active(mcpUnit) {
				const why = "the MCP module runs on this machine: its tokens are left as they are"
				report.Skipped = append(report.Skipped, BackupEntry{Path: operation.Target, Skip: why})
				report.Notes = append(report.Notes, "the MCP tokens were not put back: "+why)

				continue
			}
			if operation.Target == tailscaleStatePath {
				skip, err := putTailscaleState(ctx, restorer, units, opts.Destination, remote)
				if err != nil {
					return fmt.Errorf("restoring %s: %w", operation.Source, err)
				}
				if skip != "" {
					report.Skipped = append(report.Skipped, BackupEntry{Path: operation.Target, Skip: skip})
					// the rebuild shows the notes, not the skipped list
					report.Notes = append(report.Notes, "the place of this box on the relay's private network was not put back: "+skip)

					continue
				}
				tailscaleBack = true
				report.Restored = append(report.Restored, operation)

				continue
			}
			// a box that took part in a change of master after the backup keeps its place in
			// the fleet: the backup's would make it follow, or be, a master that is no more
			genHere := 0
			if !opts.Clone && filepath.Clean(operation.Target) == filepath.Clean(fleetDir) {
				if genHere, err = keepFleetAside(); err != nil {
					return err
				}
			}
			folderCtx := ctx
			if operation.Target == "/etc/casaos" {
				folderCtx = configRestoreCtx
			}
			switch {
			case operation.Directory && operation.Empty:
				err = restoreMarkedFolder(folderCtx, restorer, opts.Destination, remote, operation.Source)
			case operation.Directory:
				err = restorer.RestoreDirectory(folderCtx, opts.Destination, remote, operation.Source)
			default:
				err = restorer.RestoreFile(ctx, opts.Destination, remote, operation.Source)
			}
			absent := false
			if operation.Directory && leftOutByAnOldBackup(ctx, restorer, manifest, opts.Destination, root, remote, err) {
				// said missing, and the restore goes on
				absent, err = true, makeRestoredFolder(operation.Source)
			}
			// the copy brings private keys back, maybe with default modes: tightened at
			// once, a half-done copy included, so before any service starts again
			if tightened(operation.Source) {
				if tightenErr := tightenRestored(operation.Source); tightenErr != nil {
					logger.Error("the permissions of a restored target could not be tightened", zap.Error(tightenErr), zap.String("target", operation.Source))
					// the data folder may sit on a disk that keeps no modes, so that is
					// only written down; the secret files are on the system's own disk
					if err == nil && slices.Contains(systemSecretFiles, operation.Source) {
						err = fmt.Errorf("it came back, and could not be made readable by root only: %w", tightenErr)
					}
				}
			}
			if operation.Directory {
				// a copy that failed halfway may have written what is left out already
				err = errors.Join(err, dropExcludedUnder(operation.Source))
			}
			if genHere > 0 {
				kept, keepErr := settleFleet(genHere, err)
				if keepErr != nil {
					return errors.Join(err, keepErr)
				}
				if kept && err == nil {
					report.Skipped = append(report.Skipped, BackupEntry{Path: operation.Target, Skip: fleetNewerHere})
					report.Notes = append(report.Notes, "this box's place in its fleet was left as it is: "+fleetNewerHere)

					continue
				}
			}
			if err != nil {
				return fmt.Errorf("restoring %s: %w", operation.Source, err)
			}
			if absent {
				report.Missing = append(report.Missing, operation)

				continue
			}
			if operation.Target == etcCasaOS {
				// the fiches the mirror left are the backup's: their names are all that is taken
				report.Modules = moduleNamesIn(moduleFichesDir())
			}
			if operation.Target == vmDefinitionsPath {
				// at once: a VM module running here could bring this folder up to date
				report.VMs, _ = vmIndexIn(vmDefinitionsPath)
				if opts.Rebuild {
					if err := handVMsOver(); err != nil {
						report.Notes = append(report.Notes, "the virtual machines of the backup could not be kept for the VM module: "+err.Error())
					}
				}
			}
			switch {
			case operation.Source == rcloneConfigPath:
				rcloneTouched = true
			case servedByGateway(operation.Source):
				gatewayTouched = true
			}

			report.Restored = append(report.Restored, operation)
		}

		return nil
	}()
	// said even when a later step failed: the fleet folder is back all the same
	if asOf, ok := masterCameBack(report.Restored, opts.Stamp); ok {
		report.FleetAsOf = asOf
		report.Notes = append(report.Notes, masterAsOfNote(asOf))
	}
	if err != nil {
		publishBackupError(ctx, err)
		return report, err
	}

	if !opts.Rebuild {
		if note := modulesNotHere(report.Modules); note != "" {
			report.Notes = append(report.Notes, note)
		}
		if note := vmsNotHere(report.VMs, vmsHere); note != "" {
			report.Notes = append(report.Notes, note)
		}
	}

	// Last, once nothing more goes through the daemon: it reads its configuration
	// at start, and the file under it has just been replaced.
	if rcloneTouched {
		if err := units.Restart(rcloneUnit); err != nil {
			logger.Error("rclone did not restart after its configuration was put back", zap.Error(err))
		}
	}

	publishBackupEnd(ctx)

	// After everything else: it reads its certificates and routes at start, and
	// writes back from memory only guard-state.json, which a backup leaves out.
	if gatewayTouched {
		if err := units.Restart(gatewayUnit); err != nil {
			logger.Error("the gateway did not restart after its files were put back", zap.Error(err))
		}
	}

	return report, nil
}

// SystemRestoreOnDemand runs one restore of the box and records it.
func SystemRestoreOnDemand(ctx context.Context, restorer BackupRestorer, units unitControl, opts SystemRestoreOptions) (RestoreReport, error) {
	record := BackupRunRecord{
		App: SystemBackupName, Destination: opts.Destination, Stamp: opts.Stamp,
		StartedAt: time.Now(), Scheduled: false, ContainersStopped: true, Restore: true,
	}

	report, err := RestoreSystemBackup(ctx, restorer, units, opts)

	record.FinishedAt = time.Now()
	record.Copied = len(report.Restored)
	record.SkippedCount = len(report.Missing)
	record.FleetAsOf = report.FleetAsOf
	if err != nil {
		record.Error = err.Error()
	}
	if logErr := RecordBackupRun(record); logErr != nil {
		logger.Error("a restore ran and could not be written down", zap.Error(logErr), zap.String("app", SystemBackupName))
	}

	return report, err
}
