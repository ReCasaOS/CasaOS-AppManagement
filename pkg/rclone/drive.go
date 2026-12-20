package rclone

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/ReCasaOS/CasaOS-Common/utils/appdata"
	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
	"go.uber.org/zap"
)

// A destination on a drive of this box (CasaOS#280) is rclone's local backend at an absolute
// folder. The drive under that folder is remembered when the destination is saved, and nothing
// is read or written there unless that same drive is mounted: a USB drive unplugged leaves its
// mount point a folder of the system disk, and a backup would fill that disk instead.

// LocalBackend is rclone's name for a folder of this box.
const LocalBackend = "local"

// driveOption keeps the drive's identity on the destination's raw remote: rclone keeps an option
// its backend does not know, so it goes wherever the destination's options go and dies with it.
const driveOption = "casaos_drive"

// MinDriveFree is the room a drive must have left before anything is copied to it.
// shortcut: a fixed floor, as the size of the next backup is not known before it runs; measure it if full drives still fail mid-run.
const MinDriveFree = 1 << 30

// localRoots are where a destination folder may be, as for sync tasks: the data folder and the
// places drives are mounted. Nothing of the system is under them.
var localRoots = []string{"/DATA", "/media", "/mnt"}

// mount is the filesystem a folder is on, as findmnt says.
type mount struct {
	Target string `json:"target"`
	Source string `json:"source"`
	FSType string `json:"fstype"`
	UUID   string `json:"uuid"`
}

// findMount answers the filesystem the existing folder p is on; replaceable in tests.
var findMount = func(p string) (mount, error) {
	out, err := exec.Command("findmnt", "-J", "-o", "TARGET,SOURCE,FSTYPE,UUID", "-T", p).Output()
	if err != nil {
		return mount{}, fmt.Errorf("the drive under %s could not be found: %w", p, err)
	}

	return topMount(p, out)
}

// errNotMounted is a drive mounted on demand (x-systemd.automount) that is not mounted yet: only
// its autofs placeholder is there, on top of the system disk.
var errNotMounted = errors.New("the drive is not mounted")

// topMount reads findmnt's answer. A drive mounted on demand is two filesystems at one target,
// autofs first and the drive on top (CasaOS#352): the last one that is not autofs is the drive.
// autofs alone is a drive not mounted yet, answered as such, never as a place to write.
func topMount(p string, out []byte) (mount, error) {
	var parsed struct {
		Filesystems []mount `json:"filesystems"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil || len(parsed.Filesystems) == 0 {
		return mount{}, fmt.Errorf("the drive under %s could not be read from findmnt", p)
	}
	for i := len(parsed.Filesystems) - 1; i >= 0; i-- {
		if parsed.Filesystems[i].FSType != "autofs" {
			return parsed.Filesystems[i], nil
		}
	}

	return parsed.Filesystems[0], nil
}

// cleanLocalRoot checks a destination folder typed or picked by a person: absolute, written
// plainly, and under one of localRoots, links followed. It answers the folder as rclone gets it.
func cleanLocalRoot(root string) (string, error) {
	if len(root) > 1 {
		root = strings.TrimRight(root, "/")
	}
	if root == "" {
		return "", errors.New("a destination on a drive of this box needs its folder, such as /media/usb/backups")
	}
	if !path.IsAbs(root) || path.Clean(root) != root {
		return "", fmt.Errorf("%q is not a folder written as /media/usb/backups: start it with / and leave out . and ..", root)
	}
	if !underLocalRoots(root) {
		return "", fmt.Errorf("%s is not under %s: a backup goes on a drive, never among the system's files", root, strings.Join(localRoots, ", "))
	}
	_, real, err := existingPart(root)
	if err != nil {
		return "", err
	}
	if !underLocalRoots(real) {
		return "", fmt.Errorf("%s leads to %s through a link, which is not under %s", root, real, strings.Join(localRoots, ", "))
	}
	if err := appdata.RefuseManagedOverlap(root); err != nil {
		return "", err
	}
	if err := appdata.RefuseManagedOverlap(real); err != nil {
		return "", err
	}

	return root, nil
}

func underLocalRoots(p string) bool {
	for _, top := range localRoots {
		if strings.HasPrefix(p, top+"/") {
			return true
		}
	}

	return false
}

// existingPart answers the deepest folder of p that exists, its links followed, and p as it
// really is: that folder with the rest of p, not made yet, put back.
func existingPart(p string) (existing, real string, err error) {
	rest := ""
	for dir := p; ; dir = path.Dir(dir) {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return resolved, path.Join(resolved, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || dir == "/" {
			return "", "", fmt.Errorf("%s cannot be read: %w", dir, err)
		}
		rest = path.Join(path.Base(dir), rest)
	}
}

// driveOf answers the identity of the drive folder is on, and where that drive is mounted. The
// filesystem's UUID when it has one; a device with none could be another one on the next
// plug-in, so it is refused; a filesystem that is no device (ZFS, NFS, mergerfs) by its source.
func driveOf(folder string) (identity, target string, err error) {
	existing, _, err := existingPart(folder)
	if err != nil {
		return "", "", err
	}
	m, err := findMount(existing)
	if err != nil {
		return "", "", err
	}
	switch {
	case m.FSType == "autofs":
		return "", m.Target, fmt.Errorf("%w at %s yet: open the folder or plug the drive in, then try again", errNotMounted, m.Target)
	case m.UUID != "":
		return "uuid:" + m.UUID, m.Target, nil
	case strings.HasPrefix(m.Source, "/dev/"):
		return "", m.Target, fmt.Errorf("the drive mounted at %s (%s) has no UUID, so it could not be told from another drive", m.Target, m.Source)
	default:
		return m.FSType + ":" + m.Source, m.Target, nil
	}
}

// withDrive is a local destination's folder checked and its options given the drive it is on.
// The system disk is refused: that is where an unplugged drive's folder would be.
func withDrive(root string, parameters map[string]string) (string, map[string]string, error) {
	root, err := cleanLocalRoot(root)
	if err != nil {
		return "", nil, err
	}
	identity, target, err := driveOf(root)
	if err != nil {
		return "", nil, err
	}
	// a folder of the system disk bind-mounted elsewhere has its own target, but the system's identity
	system, _, systemErr := driveOf("/")
	if target == "/" || (systemErr == nil && identity == system) {
		return "", nil, fmt.Errorf("%s is on the system disk: choose a folder on the drive the backups go to, once it is mounted", root)
	}
	parameters = maps.Clone(parameters)
	if parameters == nil {
		parameters = map[string]string{}
	}
	parameters[driveOption] = identity

	return root, parameters, nil
}

// legacyTold holds the destinations logLegacy was called for: DriveReady runs every 2 s during a copy.
var legacyTold sync.Map

// logLegacy is replaced by tests: the shared logger is not initialised there.
var logLegacy = func(name string) {
	logger.Warn("backup destination is a folder of this box saved before drives were remembered: its drive is not checked until it is saved again", zap.String("destination", name))
}

// DriveReady says whether a destination can be used now. Any destination that is not a folder of
// this box can. A folder of this box can when the drive it was saved on is the one mounted there,
// and, when writing, when that drive has MinDriveFree left. Asked before every copy, as a drive can
// be unplugged between two.
func (c *Client) DriveReady(name string, writing bool) error {
	remote, options, _, err := c.backendRemote(name)
	if err != nil || options["type"] != LocalBackend {
		return err
	}
	folder := ""
	if remote != DestinationPrefix+name {
		top, err := c.configGet(DestinationPrefix + name)
		if err != nil {
			return err
		}
		folder = strings.TrimPrefix(top["remote"], remote+":")
	}
	want := options[driveOption]
	// saved before drives were remembered, through the API only: refusing it now would stop backups that
	// ran until the update, so it is used as before; saving it again gives it the drive check
	if want == "" {
		if _, told := legacyTold.LoadOrStore(name, true); !told {
			logLegacy(name)
		}

		return nil
	}
	if !path.IsAbs(folder) {
		return fmt.Errorf("destination %q does not say which drive it is on: save it again, with its drive plugged in", name)
	}
	got, target, err := driveOf(folder)
	if errors.Is(err, errNotMounted) {
		return fmt.Errorf("the drive of destination %q is not mounted at %s, so nothing was copied. Plug the drive in or mount it, then try again", name, target)
	}
	if err != nil {
		return fmt.Errorf("the drive of destination %q could not be checked, so nothing was copied: %w", name, err)
	}
	if got != want {
		return fmt.Errorf("the drive of destination %q is not mounted at %s, so nothing was copied: it would have gone to the disk mounted at %s instead. Plug the drive in or mount it, then try again", name, folder, target)
	}
	if !writing {
		return nil
	}

	existing, _, err := existingPart(folder)
	if err != nil {
		return err
	}
	var space DestinationSpace
	if err := c.call("/operations/about", map[string]string{"fs": existing}, &space); err != nil {
		return err
	}
	if space.Free != nil && *space.Free < MinDriveFree {
		return fmt.Errorf("the drive of destination %q has %d MB left, less than the %d MB a backup needs to start: free some room on it", name, *space.Free>>20, MinDriveFree>>20)
	}

	return nil
}
