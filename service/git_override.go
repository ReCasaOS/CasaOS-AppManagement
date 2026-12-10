package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/git"
	"gopkg.in/yaml.v3"
)

// GitOverrideView is a git app's own compose override (#287): the file beside the
// repository's compose file that docker compose reads after it (`docker-compose.override.yml`
// beside `docker-compose.yml`), which the repository does not track. Git updates keep it, and
// every deployment reads it: the owner's volumes, environment and `x-casaos` live there
// without touching a tracked file.
type GitOverrideView struct {
	Path string `json:"path"`
	// Content is nil when there is no such file.
	Content *string `json:"content"`
	// Tracked: the repository has a file of that name, so it is not written here.
	Tracked bool `json:"tracked"`
	// Upstream: the remote's latest commit, as the last check saw it, adds a file of that
	// name, and the update that brings it stops on the file kept here. Known once the commit
	// is fetched: a check does not fetch, the update that stopped did.
	Upstream bool `json:"upstream"`
	// Ignored: COMPOSE_FILE in the .env names the files, and not this one.
	Ignored bool `json:"ignored"`
	// Sensitive is, by service, what the files with the override reach beyond the container.
	Sensitive map[string][]string `json:"sensitive"`
	// Restarted: the save started the app again, on the build that runs.
	Restarted bool `json:"restarted"`
}

// gitOperationOverride holds an app while its override is written and it starts again.
const gitOperationOverride = "override"

// gitOverrideStartTimeout bounds a save's start, and on its own the start of the previous
// override when that one fails.
const gitOverrideStartTimeout = 20 * time.Minute

// gitOverrideCap is the largest override taken.
const gitOverrideCap = 64 << 10

// gitOverrideName is the override docker compose reads beside the repository's compose
// file, relative to root: `compose.override.yaml` beside `compose.yaml`.
func gitOverrideName(root string) string {
	for _, name := range gitComposeFileNames {
		if pathExists(filepath.Join(root, name)) {
			ext := filepath.Ext(name)
			return strings.TrimSuffix(name, ext) + ".override" + ext
		}
	}
	return "docker-compose.override.yml"
}

// gitOverrideFiles is what compose reads at root with candidate in place of the override:
// where the override is, or after the others. The override COMPOSE_FILE leaves out is added
// too, for its check only.
func gitOverrideFiles(root, override, candidate string) ([]string, error) {
	path := filepath.Join(root, override)
	// COMPOSE_FILE may name the override before it exists
	files, err := gitComposeFileEnvAllowing(root, filepath.Join(root, ".env"), path)
	if err == nil && files == nil {
		files, err = gitComposeFiles(root, filepath.Join(root, ".env"))
	}
	if err != nil {
		return nil, err
	}
	files = slices.Clone(files)
	if i := slices.Index(files, path); i >= 0 {
		files[i] = candidate
	} else {
		files = append(files, candidate)
	}
	return files, nil
}

func gitSensitiveOf(summary *GitComposeView) map[string][]string {
	sensitive := map[string][]string{}
	if summary == nil {
		return sensitive
	}
	for _, service := range summary.Services {
		if len(service.Sensitive) > 0 {
			sensitive[service.Name] = service.Sensitive
		}
	}
	return sensitive
}

// gitOverrideView is what GetGitOverride answers for st, content aside.
func gitOverrideView(ctx context.Context, st *gitApp) (view *GitOverrideView, err error) {
	if !st.Cloned {
		return nil, GitRequestError(fmt.Sprintf("%s is not cloned yet: check it first", st.App))
	}
	name := gitOverrideName(st.Dir)
	view = &GitOverrideView{Path: name, Sensitive: map[string][]string{}}
	// unknown is not untracked: a write could replace a tracked file
	if view.Tracked, err = git.IsTracked(ctx, st.Dir, name); err != nil {
		return nil, err
	}
	if !view.Tracked && st.Check != nil && st.Check.RemoteCommit != "" {
		view.Upstream = git.HasPath(ctx, st.Dir, st.Check.RemoteCommit, name)
	}
	named, _ := gitComposeFileEnvAllowing(st.Dir, filepath.Join(st.Dir, ".env"), filepath.Join(st.Dir, name))
	view.Ignored = named != nil && !slices.Contains(named, filepath.Join(st.Dir, name))

	return view, nil
}

// GetGitOverride is the override of the app named, with what the files with it reach beyond
// the container.
func GetGitOverride(ctx context.Context, name string) (*GitOverrideView, error) {
	st, err := findGitApp(ctx, name)
	if err != nil {
		return nil, err
	}
	view, err := gitOverrideView(ctx, st)
	if err != nil {
		return nil, err
	}

	repo, err := os.OpenRoot(st.Dir)
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	// whole: null says there is no file, never that it is large
	if buf, err := repo.ReadFile(view.Path); err == nil {
		text := string(buf)
		view.Content = &text
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	summary, _ := gitComposeSummary(st.Dir)
	view.Sensitive = gitSensitiveOf(summary)

	return view, nil
}

// SetGitOverride checks content as the override of the app named: with the repository's
// compose files it must load as a project. Unless dryRun it is then written (empty, the file
// is removed), and a deployed app started again on the build that runs; an app that does not
// start with it gets the previous override back. The answer says what the files with it reach
// beyond the container, which a dry run shows before anything is written.
func SetGitOverride(ctx context.Context, name, content string, dryRun bool) (*GitOverrideView, error) {
	if len(content) > gitOverrideCap {
		return nil, GitRequestError(fmt.Sprintf("the override is larger than %d KiB", gitOverrideCap>>10))
	}

	end, err := Begin(name, gitOperationOverride)
	if err != nil {
		return nil, err
	}
	defer end()

	st, err := findGitApp(ctx, name)
	if err != nil {
		return nil, err
	}
	view, err := gitOverrideView(ctx, st)
	if err != nil {
		return nil, err
	}
	if view.Tracked {
		return nil, GitRequestError(fmt.Sprintf("the repository tracks %s: change it there", view.Path))
	}
	if st.Origin == gitOriginAdoptable {
		// its containers run as they were started: a saved override would not reach them
		return nil, GitRequestError(fmt.Sprintf("%s is not deployed by CasaOS yet: deploy it once from the Repository tab first", st.App))
	}

	repo, err := os.OpenRoot(st.Dir)
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	if !gitEnvFileWritable(repo, view.Path) {
		return nil, GitRequestError(fmt.Sprintf("%s cannot be written", view.Path))
	}

	remove := strings.TrimSpace(content) == ""
	if !remove {
		if err := checkGitOverride(ctx, st, view, content); err != nil {
			return nil, err
		}
		view.Content = &content
	} else {
		named, err := gitComposeFileEnvAllowing(st.Dir, filepath.Join(st.Dir, ".env"), filepath.Join(st.Dir, view.Path))
		if err != nil {
			return nil, GitRequestError(err.Error())
		}
		if slices.Contains(named, filepath.Join(st.Dir, view.Path)) {
			return nil, GitRequestError(fmt.Sprintf("COMPOSE_FILE in the .env names %s: take it out there before deleting the file", view.Path))
		}
		summary, _ := gitComposeSummaryOf(gitOverrideFilesWithout(st.Dir, view.Path))
		view.Sensitive = gitSensitiveOf(summary)
	}
	if dryRun {
		return view, nil
	}

	// whole, whatever its size, or the save is refused: a failed start puts it back
	var previous *string
	if buf, err := repo.ReadFile(view.Path); err == nil {
		text := string(buf)
		previous = &text
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := writeGitOverride(repo, view.Path, view.Content); err != nil {
		return nil, err
	}
	if st.Deployed == nil {
		return view, nil // the first deployment reads it
	}

	// the start and its recovery go to the end once begun, whoever stopped waiting for them
	run, cancel := context.WithTimeout(context.WithoutCancel(ctx), gitOverrideStartTimeout)
	defer cancel()
	if err := gitDocker.Start(run, st.App, st.Dir); err != nil {
		if rerr := writeGitOverride(repo, view.Path, previous); rerr != nil {
			return nil, fmt.Errorf("%s did not start with the override, and the previous one could not be put back: %v (%w)", st.App, rerr, err)
		}
		// a bound of its own: the first start may have used all of its time
		again, cancelAgain := context.WithTimeout(context.WithoutCancel(ctx), gitOverrideStartTimeout)
		defer cancelAgain()
		if serr := gitDocker.Start(again, st.App, st.Dir); serr != nil {
			return nil, fmt.Errorf("%s did not start with the override, nor with the previous one put back: %v (%w)", st.App, serr, err)
		}
		return nil, GitRequestError(fmt.Sprintf("%s did not start with the override, so the previous one is back: %v", st.App, err))
	}
	view.Restarted = true

	return view, nil
}

// checkGitOverride loads the repository's compose files with content as the override, and
// puts in view what they reach beyond the container. The content is checked from a file of
// its own beside the others, so that relative paths read as they will.
func checkGitOverride(ctx context.Context, st *gitApp, view *GitOverrideView, content string) error {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil || doc == nil {
		return GitRequestError("the override is not a compose file: a YAML mapping is expected")
	}

	file, err := os.CreateTemp(st.Dir, ".casaos-override-*"+filepath.Ext(view.Path))
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(content)
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}

	files, err := gitOverrideFiles(st.Dir, view.Path, file.Name())
	if err != nil {
		return err
	}
	if _, err := loadGitProjectFiles(ctx, st.App, st.Dir, filepath.Join(st.Dir, ".env"), files); err != nil {
		return GitRequestError(fmt.Sprintf("the compose files do not load with the override: %v", err))
	}
	summary, err := gitComposeSummaryOf(files)
	if err != nil {
		return GitRequestError(fmt.Sprintf("the override cannot be read: %v", err))
	}
	view.Sensitive = gitSensitiveOf(summary)

	return nil
}

// copyGitOverride puts the app's own override, kept at dir, in worktree, a build's checkout
// of a commit, so that the build reads the files a deployment will run. A commit that has a
// file of that name keeps its own, and a file dir's commit tracks is the repository's, not
// the app's: a commit that deleted it must not get it back.
func copyGitOverride(ctx context.Context, dir, worktree string) error {
	name := gitOverrideName(worktree)
	if tracked, err := git.IsTracked(ctx, dir, name); err != nil || tracked {
		return err
	}
	repo, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer repo.Close()
	info, err := repo.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return nil
	}
	if err != nil {
		return err
	}
	content, err := repo.ReadFile(name)
	if err != nil {
		return err
	}

	work, err := os.OpenRoot(worktree)
	if err != nil {
		return err
	}
	defer work.Close()
	if _, err := work.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		return err // the commit's own, or what cannot be told
	}
	text := string(content)
	return writeGitOverride(work, name, &text)
}

// gitOverrideFilesWithout is the files compose reads at root, the override left out.
func gitOverrideFilesWithout(root, override string) []string {
	files, err := gitComposeFiles(root, filepath.Join(root, ".env"))
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(files), func(f string) bool { return f == filepath.Join(root, override) })
}

// writeGitOverride writes content as name, mode 0600 (it may hold secrets), or removes the
// file when content is nil. The content goes to a file of its own first, renamed over name:
// a write that fails leaves the previous override whole.
func writeGitOverride(repo *os.Root, name string, content *string) error {
	if content == nil {
		if err := repo.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	temp := fmt.Sprintf("%s.casaos-%d", name, time.Now().UnixNano())
	file, err := repo.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = file.Chmod(0o600)
	if err == nil {
		_, err = file.WriteString(*content)
	}
	if err == nil {
		err = file.Sync()
	}
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = repo.Rename(temp, name)
	}
	if err != nil {
		_ = repo.Remove(temp)
	}
	return err
}
