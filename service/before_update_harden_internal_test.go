package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gotest.tools/v3/assert"
)

// The saved compose file is written from the bytes that were checked: a change on disk after
// the check never reaches the app's folder.
func TestAPutBackWritesTheSavedFilesItChecked(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
	m, err := take(t, f, false)
	assert.NilError(t, err)
	assert.NilError(t, os.WriteFile(f.app.ComposeFiles[0], []byte("services: {y: {}}\n"), 0o644))

	saved := filepath.Join(beforeUpdateDir("web"), m.Files[0].Copy)
	real := copyTreeInto
	t.Cleanup(func() { copyTreeInto = real })
	copyTreeInto = func(ctx context.Context, src, dst string, dir int, name string) error {
		// the data goes back first: by then the saved files were checked
		assert.NilError(t, os.WriteFile(saved, []byte("services: {x: {}}\n"), 0o600))
		return real(ctx, src, dst, dir, name)
	}

	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), f.app, m))
	assert.Equal(t, readText(t, f.app.ComposeFiles[0]), "services: {}\n")
	assert.Equal(t, readText(t, filepath.Join(f.data, "a.txt")), "one")
}

// A folder of the copy that is a link, even to the very same content, is never followed: the
// put back is refused and the app's folder is left as it is.
func TestAPutBackRefusesACopyFolderThatIsALink(t *testing.T) {
	for _, name := range []string{"data/0", "data", "web", "before-update"} {
		t.Run(name, func(t *testing.T) {
			f := newCopyFixture(t)
			assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
			m, err := take(t, f, false)
			assert.NilError(t, err)
			assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("two"), 0o644))

			at := map[string]string{
				"data/0":        filepath.Join(beforeUpdateDir("web"), "data", "0"),
				"data":          filepath.Join(beforeUpdateDir("web"), "data"),
				"web":           beforeUpdateDir("web"),
				"before-update": BeforeUpdateRoot,
			}[name]
			elsewhere := filepath.Join(t.TempDir(), "elsewhere")
			assert.NilError(t, os.Rename(at, elsewhere))
			assert.NilError(t, os.Symlink(elsewhere, at))

			err = putBeforeUpdateDataBack(context.Background(), f.app, m)
			assert.Assert(t, errors.Is(err, errNothingPutBack), "%v", err)
			assert.Equal(t, readText(t, filepath.Join(f.data, "a.txt")), "two")
			assert.Equal(t, readText(t, f.app.ComposeFiles[0]), "services: {}\n")
		})
	}
}

// A folder of <app>.new that is a link when the copier reaches it: the take fails and nothing
// is written where it leads.
func TestATakeWritesNothingThroughALinkInItsNewCopy(t *testing.T) {
	for _, name := range []string{"data", "data/0"} {
		t.Run(name, func(t *testing.T) {
			f := newCopyFixture(t)
			assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
			elsewhere := t.TempDir()

			real := copyTree
			t.Cleanup(func() { copyTree = real })
			linked := false
			copyTree = func(ctx context.Context, src, dst string) error {
				data := filepath.Join(beforeUpdateDir("web")+".new", "data")
				if linked {
					return real(ctx, src, dst)
				}
				linked = true
				if name == "data" {
					_ = os.RemoveAll(data)
					assert.NilError(t, os.Symlink(elsewhere, data))
				} else {
					assert.NilError(t, os.MkdirAll(data, 0o700))
					assert.NilError(t, os.Symlink(elsewhere, filepath.Join(data, "0")))
				}
				return real(ctx, src, dst)
			}

			_, err := take(t, f, false)
			assert.Assert(t, err != nil)
			entries, err := os.ReadDir(elsewhere)
			assert.NilError(t, err)
			assert.Equal(t, len(entries), 0)
		})
	}
}

func asRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("owners can be kept only as root")
	}
}

func lstatT(t *testing.T, p string) unix.Stat_t {
	t.Helper()
	var st unix.Stat_t
	assert.NilError(t, unix.Lstat(p, &st))
	return st
}

// The owner, the mode and the times of a file, a folder and a link are kept, the folder's own too.
func TestTheCopierKeepsOwnerModeAndTimes(t *testing.T) {
	asRoot(t)
	src, dst := filepath.Join(t.TempDir(), "src"), filepath.Join(t.TempDir(), "dst")
	assert.NilError(t, os.MkdirAll(filepath.Join(src, "d"), 0o750))
	assert.NilError(t, os.WriteFile(filepath.Join(src, "f"), []byte("one"), 0o640))
	assert.NilError(t, os.WriteFile(filepath.Join(src, "d", "g"), []byte("two"), 0o604))
	assert.NilError(t, os.Symlink("f", filepath.Join(src, "l")))
	when := []unix.Timespec{unix.NsecToTimespec(time.Date(2020, 1, 2, 3, 4, 5, 6, time.UTC).UnixNano()), unix.NsecToTimespec(time.Date(2021, 1, 2, 3, 4, 5, 7, time.UTC).UnixNano())}
	for i, name := range []string{"f", "d/g", "l", "d", "."} {
		p := filepath.Join(src, name)
		assert.NilError(t, os.Lchown(p, 1000+i, 2000+i))
		assert.NilError(t, unix.UtimesNanoAt(unix.AT_FDCWD, p, when, unix.AT_SYMLINK_NOFOLLOW))
	}
	assert.NilError(t, os.Chmod(src, 0o710))

	assert.NilError(t, copyTree(context.Background(), src, dst))

	for _, name := range []string{"f", "d/g", "l", "d", "."} {
		want, got := lstatT(t, filepath.Join(src, name)), lstatT(t, filepath.Join(dst, name))
		assert.Equal(t, got.Mode, want.Mode, name)
		assert.Equal(t, got.Uid, want.Uid, name)
		assert.Equal(t, got.Gid, want.Gid, name)
		assert.Equal(t, got.Mtim, want.Mtim, name)
	}
	assert.Equal(t, readText(t, filepath.Join(dst, "d", "g")), "two")
}

// A link is copied as a link: where it leads is never read.
func TestTheCopierCopiesALinkAsALink(t *testing.T) {
	host := t.TempDir()
	assert.NilError(t, os.WriteFile(filepath.Join(host, "secret"), []byte("host"), 0o600))
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "dst")
	assert.NilError(t, os.Symlink(host, filepath.Join(src, "dir")))
	assert.NilError(t, os.Symlink(filepath.Join(host, "secret"), filepath.Join(src, "file")))

	assert.NilError(t, copyTree(context.Background(), src, dst))

	for name, target := range map[string]string{"dir": host, "file": filepath.Join(host, "secret")} {
		info, err := os.Lstat(filepath.Join(dst, name))
		assert.NilError(t, err)
		assert.Assert(t, info.Mode()&fs.ModeSymlink != 0, name)
		got, err := os.Readlink(filepath.Join(dst, name))
		assert.NilError(t, err)
		assert.Equal(t, got, target)
	}
}

func TestTheCopierCopiesAFifo(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "dst")
	assert.NilError(t, unix.Mkfifo(filepath.Join(src, "p"), 0o600))
	assert.NilError(t, os.Chmod(filepath.Join(src, "p"), 0o640))

	assert.NilError(t, copyTree(context.Background(), src, dst))

	info, err := os.Lstat(filepath.Join(dst, "p"))
	assert.NilError(t, err)
	assert.Assert(t, info.Mode()&fs.ModeNamedPipe != 0)
	assert.Equal(t, info.Mode().Perm(), os.FileMode(0o640))
}

// Two tmpfs share no blocks: the copy falls back to a plain one. The run gives them with
// docker run --tmpfs /tmpfs-a --tmpfs /tmpfs-b.
func TestACopyAcrossTwoFilesystemsFallsBackToAPlainCopy(t *testing.T) {
	const tmpfsMagic = 0x01021994
	for _, d := range []string{"/tmpfs-a", "/tmpfs-b"} {
		var fsInfo unix.Statfs_t
		if unix.Statfs(d, &fsInfo) != nil || fsInfo.Type != tmpfsMagic {
			t.Skipf("%s is not a tmpfs: run with --tmpfs /tmpfs-a --tmpfs /tmpfs-b", d)
		}
	}
	src, err := os.MkdirTemp("/tmpfs-a", "src")
	assert.NilError(t, err)
	dst, err := os.MkdirTemp("/tmpfs-b", "dst")
	assert.NilError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(src); _ = os.RemoveAll(dst) })
	data := make([]byte, 3<<20+5)
	_, _ = rand.Read(data)
	assert.NilError(t, os.WriteFile(filepath.Join(src, "x"), data, 0o600))

	assert.NilError(t, copyTree(context.Background(), src, filepath.Join(dst, "copy")))

	got, err := os.ReadFile(filepath.Join(dst, "copy", "x"))
	assert.NilError(t, err)
	assert.Assert(t, bytes.Equal(got, data))
}

// The storage root itself may be a link the owner made (/DATA onto a disk): the copy works there.
func TestACopyWorksWhenTheStorageRootIsALink(t *testing.T) {
	f := newCopyFixture(t)
	wasStorage := beforeUpdateStorageRoot
	t.Cleanup(func() { beforeUpdateStorageRoot = wasStorage })
	disk := t.TempDir()
	beforeUpdateStorageRoot = filepath.Join(t.TempDir(), "DATA")
	assert.NilError(t, os.Symlink(disk, beforeUpdateStorageRoot))
	BeforeUpdateRoot = filepath.Join(beforeUpdateStorageRoot, ".recasaos", "before-update")
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))

	_, err := take(t, f, false)
	assert.NilError(t, err)
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("two"), 0o644))
	m, err := readCheckedBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, m != nil)
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), f.app, *m))
	assert.Equal(t, readText(t, filepath.Join(f.data, "a.txt")), "one")
}

// A stop between the swap and the checksums put in place: the sweep puts in place those of the
// copy that came back, never those of another.
func TestTheSweepPutsInPlaceTheChecksOfTheCopyThatCameBack(t *testing.T) {
	f := newCopyFixture(t)
	_, err := take(t, f, false)
	assert.NilError(t, err)
	assert.NilError(t, os.Rename(beforeUpdateSumPath("web"), beforeUpdateSumPath("web")+".new"))

	sweepBeforeUpdateCopies([]string{"web"})

	_, err = readCheckedBeforeUpdateCopy("web")
	assert.NilError(t, err)

	// .old came back: a staged sum of another copy is not its own
	dir := beforeUpdateDir("web")
	assert.NilError(t, os.Rename(dir, dir+".old"))
	assert.NilError(t, os.WriteFile(beforeUpdateSumPath("web")+".new", []byte(`{"stamp":"other","sha256":{}}`), 0o600))

	sweepBeforeUpdateCopies([]string{"web"})

	_, err = readCheckedBeforeUpdateCopy("web")
	assert.NilError(t, err)
	_, err = os.Stat(beforeUpdateSumPath("web") + ".new")
	assert.Assert(t, errors.Is(err, fs.ErrNotExist))
}

// The copies' folder made a link to a folder elsewhere: the sweep, a drop and a take leave
// what is there as it is, and the sweep says it listed nothing.
func TestTheCopiesFolderAsALinkIsLeftAlone(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
	_, err := take(t, f, false)
	assert.NilError(t, err)
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	assert.NilError(t, os.Rename(BeforeUpdateRoot, elsewhere))
	assert.NilError(t, os.Symlink(elsewhere, BeforeUpdateRoot))
	for _, d := range []string{"web.new", "other"} {
		assert.NilError(t, os.MkdirAll(filepath.Join(elsewhere, d), 0o755))
		assert.NilError(t, os.WriteFile(filepath.Join(elsewhere, d, "keep"), []byte("keep"), 0o644))
	}
	before := snapshot(t, elsewhere)

	assert.Assert(t, !sweepBeforeUpdateCopies([]string{"web"}))
	assert.DeepEqual(t, snapshot(t, elsewhere), before)

	_ = dropBeforeUpdateCopy(context.Background(), nil, "web")
	assert.DeepEqual(t, snapshot(t, elsewhere), before)

	_, err = take(t, f, false)
	assert.Assert(t, err != nil)
	assert.DeepEqual(t, snapshot(t, elsewhere), before)
}

// A folder above a put-back target made a link while the put back runs: nothing is emptied or
// written where it leads, and the put back fails.
func TestAPutBackWritesNothingThroughAParentMadeALink(t *testing.T) {
	f := newCopyFixture(t)
	a, b := filepath.Join(f.data, "x", "a"), filepath.Join(f.data, "y", "b")
	for _, d := range []string{a, b} {
		assert.NilError(t, os.MkdirAll(d, 0o755))
		assert.NilError(t, os.WriteFile(filepath.Join(d, "v"), []byte("one"), 0o644))
	}
	f.covered = []BackupEntry{{Kind: BackupKindBind, Path: a}, {Kind: BackupKindBind, Path: b}}
	m, err := take(t, f, false)
	assert.NilError(t, err)

	elsewhere := t.TempDir()
	assert.NilError(t, os.MkdirAll(filepath.Join(elsewhere, "b"), 0o755))
	assert.NilError(t, os.WriteFile(filepath.Join(elsewhere, "b", "keep"), []byte("keep"), 0o644))
	before := snapshot(t, elsewhere)
	real := copyTreeInto
	t.Cleanup(func() { copyTreeInto = real })
	linked := false
	copyTreeInto = func(ctx context.Context, src, dst string, dir int, name string) error {
		if !linked {
			linked = true
			y := filepath.Dir(b)
			assert.NilError(t, os.Rename(y, y+".moved"))
			assert.NilError(t, os.Symlink(elsewhere, y))
		}
		return real(ctx, src, dst, dir, name)
	}

	assert.Assert(t, putBeforeUpdateDataBack(context.Background(), f.app, m) != nil)
	assert.DeepEqual(t, snapshot(t, elsewhere), before)
}

// Extended attributes a filesystem or its policy will not take are skipped, not a failed copy.
func TestExtendedAttributesAFilesystemRefusesAreSkipped(t *testing.T) {
	for _, errno := range []unix.Errno{unix.ENOTSUP, unix.ENODATA, unix.ENOSYS, unix.EPERM, unix.EACCES, unix.ERANGE} {
		assert.NilError(t, ignoreNoXattr(errno), errno.Error())
	}
	assert.Assert(t, ignoreNoXattr(unix.EIO) != nil)
}
