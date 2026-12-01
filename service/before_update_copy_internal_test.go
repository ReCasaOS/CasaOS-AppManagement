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
	t.Cleanup(func() { BeforeUpdateRoot = old })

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

	return takeBeforeUpdateCopy(context.Background(), &fakeTagger{tags: map[string]string{}}, f.app, f.covered, f.notCovered, "img:1", "img:2", map[string]string{"web": "sha256:aaa"}, drop)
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
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), *read))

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
	_, err = takeBeforeUpdateCopy(context.Background(), nil, f.app, f.covered, nil, "img:2", "img:3", nil, false)
	assert.ErrorContains(t, err, "disk full")

	m, err := readBeforeUpdateCopy("web")
	assert.NilError(t, err)
	assert.Assert(t, m != nil)
	assert.Equal(t, m.From, "img:1")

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
	f.app.Name = "b"
	_, err = take(t, f, false)
	assert.NilError(t, err)

	sweepBeforeUpdateCopies([]string{"web"})

	a, _ := readBeforeUpdateCopy("web")
	b, _ := readBeforeUpdateCopy("b")
	assert.Assert(t, a != nil)
	assert.Assert(t, b == nil)
}

func TestNotCoveredFoldersAreNeverWritten(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.WriteFile(filepath.Join(f.media, "film.mkv"), []byte("big"), 0o644))
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
	m, err := take(t, f, false)
	assert.NilError(t, err)
	assert.DeepEqual(t, m.NotCovered, []string{f.media})

	assert.NilError(t, os.WriteFile(filepath.Join(f.media, "film.mkv"), []byte("edited"), 0o644))
	assert.NilError(t, putBeforeUpdateDataBack(context.Background(), m))

	text, _ := os.ReadFile(filepath.Join(f.media, "film.mkv"))
	assert.Equal(t, string(text), "edited")
}

func TestDropOldFirstRemovesThePreviousCopyBeforeWriting(t *testing.T) {
	f := newCopyFixture(t)
	assert.NilError(t, os.WriteFile(filepath.Join(f.data, "a.txt"), []byte("one"), 0o644))
	_, err := take(t, f, false)
	assert.NilError(t, err)
	daemon := &fakeTagger{tags: map[string]string{"recasaos-before-update/web-web:old": "sha256:old"}}

	var oldThere, tagThere bool
	real := copyTree
	copyTree = func(ctx context.Context, src, dst string) error {
		_, statErr := os.Stat(beforeUpdateDir("web"))
		oldThere = statErr == nil
		_, tagThere = daemon.tags["recasaos-before-update/web-web:old"]

		return real(ctx, src, dst)
	}
	t.Cleanup(func() { copyTree = real })

	m, err := takeBeforeUpdateCopy(context.Background(), daemon, f.app, f.covered, nil, "img:2", "img:3", nil, true)
	assert.NilError(t, err)
	assert.Assert(t, !oldThere)
	assert.Assert(t, !tagThere)
	read, _ := readBeforeUpdateCopy("web")
	assert.Equal(t, read.From, m.From)
	assert.Equal(t, read.From, "img:2")
}
