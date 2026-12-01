package service

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"gotest.tools/v3/assert"
)

// copyFixture is an app "web" with one covered bind, one folder not covered, a compose
// file and a .env, all under temp folders. The copy root is a temp folder too.
type copyFixture struct {
	app        *ComposeApp
	data       string // the covered bind
	media      string // not covered
	covered    []BackupEntry
	notCovered []BackupEntry
}

func newCopyFixture(t *testing.T) copyFixture {
	t.Helper()
	root := t.TempDir()
	old := BeforeUpdateRoot
	BeforeUpdateRoot = filepath.Join(root, "before-update")
	oldData := appDataRoot
	appDataRoot = filepath.Join(root, "AppData")
	oldLinks := beforeUpdateLinkRoots
	beforeUpdateLinkRoots = []string{filepath.Join(root, "mnt")}
	oldVolumes := dockerVolumesRoot
	dockerVolumesRoot = func(context.Context) (string, error) { return filepath.Join(root, "docker", "volumes"), nil }
	oldSums := BeforeUpdateSumRoot
	BeforeUpdateSumRoot = filepath.Join(root, "sums")
	t.Cleanup(func() {
		BeforeUpdateRoot, appDataRoot, dockerVolumesRoot, beforeUpdateLinkRoots, BeforeUpdateSumRoot = old, oldData, oldVolumes, oldLinks, oldSums
	})

	f := copyFixture{data: filepath.Join(root, "AppData", "web"), media: filepath.Join(root, "Media")}
	for _, d := range []string{f.data, f.media, filepath.Join(root, "apps", "web")} {
		assert.NilError(t, os.MkdirAll(d, 0o755))
	}
	compose := filepath.Join(root, "apps", "web", "docker-compose.yml")
	assert.NilError(t, os.WriteFile(compose, []byte("services: {}\n"), 0o644))
	assert.NilError(t, os.WriteFile(filepath.Join(root, "apps", "web", ".env"), []byte("A=1\n"), 0o600))
	f.app = &ComposeApp{Name: "web", WorkingDir: filepath.Join(root, "apps", "web"), ComposeFiles: []string{compose}}
	f.covered = []BackupEntry{{Kind: BackupKindBind, Path: f.data}}
	f.notCovered = []BackupEntry{{Kind: BackupKindBind, Path: f.media}}

	return f
}

// snapshot says, for every path under dir, its mode and either its content or its link target.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	assert.NilError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		assert.NilError(t, err)
		rel, _ := filepath.Rel(dir, p)
		info, err := os.Lstat(p)
		assert.NilError(t, err)
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			out[rel] = info.Mode().String() + " -> " + target
		case info.IsDir():
			out[rel] = info.Mode().String()
		default:
			text, _ := os.ReadFile(p)
			out[rel] = info.Mode().String() + " " + string(text)
		}

		return nil
	}))

	return out
}

func take(t *testing.T, f copyFixture, drop bool) (BeforeUpdateManifest, error) {
	t.Helper()

	return takeBeforeUpdateCopy(context.Background(), &fakeTagger{tags: map[string]string{}}, f.app, f.covered, f.notCovered, "img:1", "img:2", map[string]string{"web": "sha256:aaa"}, drop, "")
}

func TestACopyComesBackAsItWas(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o640))
	assert.NilError(t, os.MkdirAll(filepath.Join(f.data, "sub"), 0o750))
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "sub", "b.txt"), []byte("two"), 0o600))
	assert.NilError(t, os.Symlink("a.txt", filepath.Join(f.data, "link")))
	before := snapshot(t, f.data)

	m, err := take(t, f, false)
	assert.NilError(t, err)
	assert.Assert(t, m.Complete)
	assert.Equal(t, m.Bytes, int64(len("one")+len("two")))

	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("changed"), 0o600))
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "added.txt"), []byte("new"), 0o644))
	assert.NilError(t, os.RemoveAll(filepath.Join(f.data, "sub")))
	assert.NilError(t, os.WriteFile(f.app.ComposeFiles[0], []byte("changed"), 0o644))
	assert.NilError(t, os.Remove(f.app.EnvFile()))

	read, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, read != nil)
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), f.app, *read))

	assert.DeepEqual(t, snapshot(t, f.data), before)
	text, _ := os.ReadFile(f.app.ComposeFiles[0])
	assert.Equal(t, string(text), "services: {}\n")
	env, _ := os.ReadFile(f.app.EnvFile())
	assert.Equal(t, string(env), "A=1\n")
}

func TestAnInterruptedCopyLeavesThePreviousOne(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
	_, err := take(t, f, false)
	assert.NilError(t, err)

	real := copyTree
	copyTree = func(context.Context, string, string) error { return errors.New("disk full") }
	t.Cleanup(func() { copyTree = real })
	_, err = takeBeforeUpdateCopy(context.Background(), nil, f.app, f.covered, nil, "img:2", "img:3", nil, false, "")
	assert.ErrorContains(t, err, "disk full")

	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, m != nil)
	assert.Equal(t, m.From, "img:1")
	// the previous copy is still usable: its checksums are its own
	_, err = readCheckedBeforeUpdateCopy("web")
	assert.NilError(t, err)

	// what a crash would leave: the sweep removes it
	assert.NilError(t, os.MkdirAll(beforeUpdateDir("web")+".new", 0o700))
	sweepBeforeUpdateCopies([]string{"web"})
	_, err = os.Stat(beforeUpdateDir("web") + ".new")
	assert.Assert(t, errors.Is(err, fs.ErrNotExist))
	m, _ = readBeforeUpdateCopy("web")
	assert.Assert(t, m != nil)
}

func TestACopyWithoutCompleteIsNone(t *testing.T) {
	newCopyFixture(t)
	assert.NilError(t, os.MkdirAll(beforeUpdateDir("web"), 0o700))
	assert.NilError(t, os.WriteFile(filepath.Join(beforeUpdateDir("web"), "manifest.json"), []byte(`{"app":"web","complete":false}`), 0o600))

	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, m == nil)

	sweepBeforeUpdateCopies([]string{"web"})
	_, err = os.Stat(beforeUpdateDir("web"))
	assert.Assert(t, errors.Is(err, fs.ErrNotExist))
}

func TestTheSweepDropsCopiesOfAppsThatAreGone(t *testing.T) {
	f := newCopyFixture(t)
	_, err := take(t, f, false)
	assert.NilError(t, err)
	f.app.Name, f.covered = "b", nil
	_, err = take(t, f, false)
	assert.NilError(t, err)

	sweepBeforeUpdateCopies([]string{"web"})

	a, _ := readBeforeUpdateCopy("web")
	b, _ := readBeforeUpdateCopy("b")
	assert.Assert(t, a != nil)
	assert.Assert(t, b == nil)
	_, err = os.Stat(beforeUpdateSumPath("b"))
	assert.Assert(t, errors.Is(err, fs.ErrNotExist), "the checksums of a gone app's copy stay")
	_, err = os.Stat(beforeUpdateSumPath("web"))
	assert.NilError(t, err)
}

func TestNotCoveredFoldersAreNeverWritten(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.WriteFile(filepath.Join(f.media, "film.mkv"), []byte("big"), 0o644))
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
	m, err := take(t, f, false)
	assert.NilError(t, err)
	assert.DeepEqual(t, m.NotCovered, []string{f.media})

	assert.NilError(t, os.WriteFile(filepath.Join(f.media, "film.mkv"), []byte("edited"), 0o644))
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), f.app, m))

	text, _ := os.ReadFile(filepath.Join(f.media, "film.mkv"))
	assert.Equal(t, string(text), "edited")
}

func TestDropOldFirstRemovesThePreviousCopyBeforeWriting(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
	first, err := take(t, f, false)
	assert.NilError(t, err)
	oldTag := "recasaos-before-update/web:web-" + first.Stamp
	daemon := &fakeTagger{tags: map[string]string{oldTag: "sha256:old"}}

	var oldThere, tagThere bool
	real := copyTree
	copyTree = func(ctx context.Context, src, dst string) error {
		_, statErr := os.Stat(beforeUpdateDir("web"))
		oldThere = statErr == nil
		_, tagThere = daemon.tags[oldTag]

		return real(ctx, src, dst)
	}
	t.Cleanup(func() { copyTree = real })

	m, err := takeBeforeUpdateCopy(context.Background(), daemon, f.app, f.covered, nil, "img:2", "img:3", nil, true, "")
	assert.NilError(t, err)
	assert.Assert(t, !oldThere)
	assert.Assert(t, !tagThere)
	read, _ := readBeforeUpdateCopy("web")
	assert.Equal(t, read.From, m.From)
	assert.Equal(t, read.From, "img:2")
}

func TestACoveredSymlinkToAFolderIsCopiedThrough(t *testing.T) {
	f := newCopyFixture(t)
	real := filepath.Join(beforeUpdateLinkRoots[0], "disk2", "web")
	assert.NilError(t, os.MkdirAll(real, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(real, "a.txt"), []byte("one"), 0o644))
	assert.NilError(t, os.Remove(f.data))
	assert.NilError(t, os.Symlink(real, f.data))

	m, err := take(t, f, false)
	assert.NilError(t, err)
	assert.Equal(t, m.Bytes, int64(3))

	assert.NilError(t, os.WriteFile(filepath.Join(real, "a.txt"), []byte("changed"), 0o644))
	assert.NilError(t, os.WriteFile(filepath.Join(real, "added.txt"), []byte("x"), 0o644))
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), f.app, m))

	info, err := os.Lstat(f.data)
	assert.NilError(t, err)
	assert.Assert(t, info.Mode()&fs.ModeSymlink != 0)
	text, _ := os.ReadFile(filepath.Join(real, "a.txt"))
	assert.Equal(t, string(text), "one")
	_, err = os.Stat(filepath.Join(real, "added.txt"))
	assert.Assert(t, errors.Is(err, fs.ErrNotExist))
}

func TestAMissingFolderComesBackReadableByOthers(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.RemoveAll(f.data))

	m, err := take(t, f, false)
	assert.NilError(t, err)
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), f.app, m))

	info, err := os.Stat(f.data)
	assert.NilError(t, err)
	assert.Equal(t, info.Mode().Perm(), os.FileMode(0o755))
}

// both complete, no <app>: a stop between the two renames of the swap
func TestTheSweepKeepsACompleteCopyLeftByASwap(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
	_, err := take(t, f, false)
	assert.NilError(t, err)
	dir := beforeUpdateDir("web")
	assert.NilError(t, os.Rename(dir, dir+".old"))
	f.app.ComposeFiles = f.app.ComposeFiles[:1]
	m, err := takeBeforeUpdateCopy(context.Background(), nil, f.app, f.covered, nil, "img:2", "img:3", nil, false, "")
	assert.NilError(t, err)
	assert.NilError(t, os.Rename(dir, dir+".new")) // newer one, as the swap leaves it

	sweepBeforeUpdateCopies([]string{"web"})

	got, _ := readBeforeUpdateCopy("web")
	assert.Assert(t, got != nil)
	assert.Equal(t, got.From, m.From)
	_, err = os.Stat(dir + ".old")
	assert.Assert(t, errors.Is(err, fs.ErrNotExist))

	// only .old complete
	assert.NilError(t, os.Rename(dir, dir+".old"))
	sweepBeforeUpdateCopies([]string{"web"})
	got, _ = readBeforeUpdateCopy("web")
	assert.Assert(t, got != nil)
}

func TestAManifestPointingOutsideIsRefused(t *testing.T) {
	f := newCopyFixture(t)
	victim := filepath.Join(filepath.Dir(f.data), "victim")
	assert.NilError(t, os.MkdirAll(victim, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(victim, "keep.txt"), []byte("keep"), 0o644))
	good, err := take(t, f, false)
	assert.NilError(t, err)

	cases := map[string]func(m *BeforeUpdateManifest){
		"path outside the app":  func(m *BeforeUpdateManifest) { m.Entries[0].Path = victim },
		"path climbing out":     func(m *BeforeUpdateManifest) { m.Entries[0].Path = f.data + "/../victim" },
		"another app's data":    func(m *BeforeUpdateManifest) { m.Entries[0].Path = f.data + "-other" },
		"copy climbing out":     func(m *BeforeUpdateManifest) { m.Entries[0].Copy = "../../x" },
		"compose path relative": func(m *BeforeUpdateManifest) { m.Files[0].Path = "docker-compose.yml" },
		"compose copy absolute": func(m *BeforeUpdateManifest) { m.Files[0].Copy = "/etc/passwd" },
		"app name with a slash": func(m *BeforeUpdateManifest) { m.App = "../web" },
	}
	for name, change := range cases {
		m := good
		m.Entries = append([]BeforeUpdateEntry(nil), good.Entries...)
		m.Files = append([]BeforeUpdateEntry(nil), good.Files...)
		change(&m)

		assert.Assert(t, putBeforeUpdateDataBack(context.Background(), f.app, m) != nil, name)
	}
	text, _ := os.ReadFile(filepath.Join(victim, "keep.txt"))
	assert.Equal(t, string(text), "keep")
}

func TestACopyOfAnotherAppIsNotRead(t *testing.T) {
	f := newCopyFixture(t)
	_, err := take(t, f, false)
	assert.NilError(t, err)
	assert.NilError(t, os.Rename(beforeUpdateDir("web"), beforeUpdateDir("other")))

	m, _ := readBeforeUpdateCopy("other")

	assert.Assert(t, m == nil)
}

func TestALinkSwappedAfterTheCopyIsRefused(t *testing.T) {
	f := newCopyFixture(t)
	disk := filepath.Join(beforeUpdateLinkRoots[0], "disk2")
	a, b := filepath.Join(disk, "a"), filepath.Join(disk, "b")
	for _, d := range []string{a, b} {
		assert.NilError(t, os.MkdirAll(d, 0o755))
	}
	assert.NilError(t, os.WriteFile(filepath.Join(a, "a.txt"), []byte("one"), 0o644))
	assert.NilError(t, os.WriteFile(filepath.Join(b, "keep.txt"), []byte("keep"), 0o644))
	assert.NilError(t, os.Remove(f.data))
	assert.NilError(t, os.Symlink(a, f.data))
	m, err := take(t, f, false)
	assert.NilError(t, err)

	assert.NilError(t, os.Remove(f.data))
	assert.NilError(t, os.Symlink(b, f.data))

	assert.Assert(t, putBeforeUpdateDataBack(context.Background(), f.app, m) != nil)
	_, err = os.Stat(filepath.Join(b, "keep.txt"))
	assert.NilError(t, err)
}

func TestATakeRefusesALinkLeavingTheApp(t *testing.T) {
	f := newCopyFixture(t)
	out := filepath.Join(filepath.Dir(f.data), "..", "elsewhere")
	assert.NilError(t, os.MkdirAll(out, 0o755))
	assert.NilError(t, os.Symlink(out, filepath.Join(f.data, "out")))
	f.covered = []BackupEntry{{Kind: BackupKindBind, Path: filepath.Join(f.data, "out")}}

	_, err := take(t, f, false)

	assert.ErrorContains(t, err, "not web's")
}

func TestACoveredSymlinkToAFileKeepsTheLink(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "real.conf"), []byte("one"), 0o644))
	link := filepath.Join(f.data, "conf")
	assert.NilError(t, os.Symlink("real.conf", link))
	f.covered = []BackupEntry{{Kind: BackupKindBind, Path: link}}
	m, err := take(t, f, false)
	assert.NilError(t, err)

	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "real.conf"), []byte("changed"), 0o644))
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), f.app, m))

	info, err := os.Lstat(link)
	assert.NilError(t, err)
	assert.Assert(t, info.Mode()&fs.ModeSymlink != 0)
	text, _ := os.ReadFile(filepath.Join(f.data, "real.conf"))
	assert.Equal(t, string(text), "one")
}

func TestAVolumeUnderACustomRootIsCopiedAndPutBack(t *testing.T) {
	f := newCopyFixture(t)
	root, _ := dockerVolumesRoot(context.Background())
	vol := filepath.Join(root, "web_db", "_data")
	assert.NilError(t, os.MkdirAll(vol, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(vol, "x"), []byte("one"), 0o644))
	f.covered = []BackupEntry{{Kind: BackupKindVolume, Path: vol}}
	m, err := take(t, f, false)
	assert.NilError(t, err)

	assert.NilError(t, os.WriteFile(filepath.Join(vol, "x"), []byte("changed"), 0o644))
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), f.app, m))

	text, _ := os.ReadFile(filepath.Join(vol, "x"))
	assert.Equal(t, string(text), "one")

	// a volume outside the daemon's root is refused at take, not at rollback
	f.covered = []BackupEntry{{Kind: BackupKindVolume, Path: "/var/lib/other/web_db/_data"}}
	_, err = take(t, f, false)
	assert.ErrorContains(t, err, "not web's")
}

func TestALinkToAnotherDiskIsFollowed(t *testing.T) {
	f := newCopyFixture(t)
	disk := filepath.Join(beforeUpdateLinkRoots[0], "disk", "db")
	assert.NilError(t, os.MkdirAll(disk, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(disk, "x"), []byte("one"), 0o644))
	link := filepath.Join(f.data, "db")
	assert.NilError(t, os.Symlink(disk, link))
	f.covered = []BackupEntry{{Kind: BackupKindBind, Path: link}}
	m, err := take(t, f, false)
	assert.NilError(t, err)

	assert.NilError(t, os.WriteFile(filepath.Join(disk, "x"), []byte("changed"), 0o644))
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), f.app, m))

	text, _ := os.ReadFile(filepath.Join(disk, "x"))
	assert.Equal(t, string(text), "one")
}

func TestALinkIntoTheCopiesThemselvesIsRefused(t *testing.T) {
	f := newCopyFixture(t)
	beforeUpdateLinkRoots = []string{filepath.Dir(BeforeUpdateRoot)} // like /DATA, which holds them
	assert.NilError(t, os.MkdirAll(BeforeUpdateRoot, 0o755))
	link := filepath.Join(f.data, "copies")
	assert.NilError(t, os.Symlink(BeforeUpdateRoot, link))
	f.covered = []BackupEntry{{Kind: BackupKindBind, Path: link}}

	_, err := take(t, f, false)

	assert.ErrorContains(t, err, "not web's")
}

// a link to a storage root, to a parent of the copies, of the apps' folders or of the
// volumes, or to another app's folder, would have put back empty far more than the app
func TestALinkToARootOrAParentIsRefused(t *testing.T) {
	f := newCopyFixture(t)
	root := filepath.Dir(appDataRoot) // stands for /DATA
	BeforeUpdateRoot = filepath.Join(root, ".recasaos", "before-update")
	beforeUpdateLinkRoots = []string{root, filepath.Join(root, "mnt")}
	volumes, _ := dockerVolumesRoot(context.Background())

	targets := map[string]string{
		"the storage root":                    root,
		"the copies' parent":                  filepath.Dir(BeforeUpdateRoot),
		"the apps' folder":                    appDataRoot,
		"another app's folder":                filepath.Join(appDataRoot, "other"),
		"the volumes root":                    volumes,
		"a name that only starts like a root": root + "X",
	}
	for name, target := range targets {
		assert.NilError(t, os.MkdirAll(target, 0o755))
		keep := filepath.Join(target, "keep-"+filepath.Base(target))
		assert.NilError(t, os.WriteFile(keep, []byte("keep"), 0o644))
		link := filepath.Join(f.data, "l")
		_ = os.Remove(link)
		assert.NilError(t, os.Symlink(target, link))
		f.covered = []BackupEntry{{Kind: BackupKindBind, Path: link}}

		_, err := take(t, f, false)
		assert.Assert(t, err != nil, "take: "+name)

		// a manifest that names it anyway (planted before a take that let it pass)
		m := BeforeUpdateManifest{App: "web", Complete: true, Entries: []BeforeUpdateEntry{{Path: link, Copy: "data/0", Resolved: target}}}
		assert.NilError(t, os.MkdirAll(filepath.Join(beforeUpdateDir("web"), "data", "0"), 0o755))
		assert.Assert(t, putBeforeUpdateDataBack(context.Background(), f.app, m) != nil, "put back: "+name)
		_, err = os.Stat(keep)
		assert.NilError(t, err, name)
	}

	// the volumes root named as the entry itself
	f.covered = []BackupEntry{{Kind: BackupKindVolume, Path: volumes}}
	_, err := take(t, f, false)
	assert.Assert(t, err != nil)
	m := BeforeUpdateManifest{App: "web", Complete: true, Entries: []BeforeUpdateEntry{{Path: volumes, Copy: "data/0", Resolved: volumes}}}
	assert.Assert(t, putBeforeUpdateDataBack(context.Background(), f.app, m) != nil)
	_, err = os.Stat(filepath.Join(volumes, "keep-volumes"))
	assert.NilError(t, err)

	// a folder on another disk is still followed
	pg := filepath.Join(root, "mnt", "disk2", "pg")
	assert.NilError(t, os.MkdirAll(pg, 0o755))
	link := filepath.Join(f.data, "l")
	_ = os.Remove(link)
	assert.NilError(t, os.Symlink(pg, link))
	f.covered = []BackupEntry{{Kind: BackupKindBind, Path: link}}
	m, err = take(t, f, false)
	assert.NilError(t, err)
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), f.app, m))
}

func TestALinkMadeWhereNothingWasIsRefused(t *testing.T) {
	f := newCopyFixture(t)
	missing := filepath.Join(f.data, "missing")
	f.covered = []BackupEntry{{Kind: BackupKindBind, Path: missing}}
	m, err := take(t, f, false)
	assert.NilError(t, err)

	victim := filepath.Join(beforeUpdateLinkRoots[0], "victim")
	assert.NilError(t, os.MkdirAll(victim, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(victim, "keep.txt"), []byte("keep"), 0o644))
	assert.NilError(t, os.Symlink(victim, missing))

	assert.Assert(t, putBeforeUpdateDataBack(context.Background(), f.app, m) != nil)
	_, err = os.Stat(filepath.Join(victim, "keep.txt"))
	assert.NilError(t, err)
}

func TestALinkThatNoLongerLeadsAnywhereIsRefused(t *testing.T) {
	f := newCopyFixture(t)
	disk := filepath.Join(beforeUpdateLinkRoots[0], "disk", "db")
	assert.NilError(t, os.MkdirAll(disk, 0o755))
	link := filepath.Join(f.data, "db")
	assert.NilError(t, os.Symlink(disk, link))
	f.covered = []BackupEntry{{Kind: BackupKindBind, Path: link}}
	m, err := take(t, f, false)
	assert.NilError(t, err)

	assert.NilError(t, os.RemoveAll(filepath.Dir(disk))) // the disk is not mounted

	assert.Assert(t, putBeforeUpdateDataBack(context.Background(), f.app, m) != nil)
	info, err := os.Lstat(link)
	assert.NilError(t, err)
	assert.Assert(t, info.Mode()&fs.ModeSymlink != 0)
}

// Docker's root moved onto a storage root: its own store must never be emptied, its volumes still can
func TestALinkIntoDockersOwnStoreIsRefused(t *testing.T) {
	f := newCopyFixture(t)
	root := filepath.Dir(appDataRoot) // stands for /DATA; the fixture's Docker root is <root>/docker
	beforeUpdateLinkRoots = []string{root}
	volumes, _ := dockerVolumesRoot(context.Background())
	store := filepath.Join(filepath.Dir(volumes), "overlay2")
	assert.NilError(t, os.MkdirAll(store, 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(store, "keep.txt"), []byte("keep"), 0o644))
	link := filepath.Join(f.data, "l")
	assert.NilError(t, os.Symlink(store, link))
	f.covered = []BackupEntry{{Kind: BackupKindBind, Path: link}}

	_, err := take(t, f, false)
	assert.Assert(t, err != nil)
	m := BeforeUpdateManifest{App: "web", Complete: true, Entries: []BeforeUpdateEntry{{Path: link, Copy: "data/0", Resolved: store}}}
	assert.NilError(t, os.MkdirAll(filepath.Join(beforeUpdateDir("web"), "data", "0"), 0o755))
	assert.Assert(t, putBeforeUpdateDataBack(context.Background(), f.app, m) != nil)
	_, err = os.Stat(filepath.Join(store, "keep.txt"))
	assert.NilError(t, err)

	vol := filepath.Join(volumes, "web_db", "_data")
	assert.NilError(t, os.MkdirAll(vol, 0o755))
	assert.NilError(t, os.Remove(link))
	assert.NilError(t, os.Symlink(vol, link))
	m, err = take(t, f, false)
	assert.NilError(t, err)
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), f.app, m))
}

func TestAParentOfAMissingEntryRelinkedIsRefused(t *testing.T) {
	f := newCopyFixture(t)
	sub := filepath.Join(f.data, "sub")
	assert.NilError(t, os.MkdirAll(sub, 0o755))
	f.covered = []BackupEntry{{Kind: BackupKindBind, Path: filepath.Join(sub, "missing")}}
	m, err := take(t, f, false)
	assert.NilError(t, err)

	victim := filepath.Join(beforeUpdateLinkRoots[0], "victim")
	assert.NilError(t, os.MkdirAll(victim, 0o755))
	assert.NilError(t, os.Remove(sub))
	assert.NilError(t, os.Symlink(victim, sub))

	assert.Assert(t, putBeforeUpdateDataBack(context.Background(), f.app, m) != nil)
	_, err = os.Lstat(filepath.Join(victim, "missing"))
	assert.Assert(t, errors.Is(err, fs.ErrNotExist))
}
