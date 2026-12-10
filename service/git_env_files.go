package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ReCasaOS/CasaOS-AppManagement/pkg/git"
	"github.com/compose-spec/compose-go/v2/dotenv"
	"gopkg.in/yaml.v3"
)

// GitEnvFileView is an `env_file` the compose files name that git does not track: a clone has
// none (`backend/.env` beside a committed `backend/env.example`, #285), and `docker compose up`
// fails without it. Until the app's first deployment succeeds, the owner writes it with the
// deployment, as the root `.env`.
type GitEnvFileView struct {
	Path string `json:"path"`
	// Template is the example committed beside it, nil when there is none.
	Template *string `json:"template"`
	Exists   bool    `json:"exists"`
}

// gitTemplateCap is the most of an example file that is read.
const gitTemplateCap = 64 << 10

// gitReadTemplate reads name, relative to the repository, as a regular file inside it: the
// repository is not trusted, and a committed link must not read a file of the box. nil when
// there is none, it is not a regular file, or it is larger than gitTemplateCap.
func gitReadTemplate(root *os.Root, name string) *string {
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() > gitTemplateCap {
		return nil
	}
	file, err := root.Open(name)
	if err != nil {
		return nil
	}
	defer file.Close()

	buf, err := io.ReadAll(io.LimitReader(file, gitTemplateCap+1))
	if err != nil || len(buf) > gitTemplateCap {
		return nil
	}
	text := string(buf)
	return &text
}

// gitEnvFileTemplate is the example beside an env_file: `backend/.env` takes
// `backend/.env.example`, `backend/.env.sample` or `backend/env.example`.
func gitEnvFileTemplate(root *os.Root, name string) *string {
	dir, base := path.Split(name)
	for _, candidate := range []string{base + ".example", base + ".sample", strings.TrimPrefix(base, ".") + ".example"} {
		if template := gitReadTemplate(root, dir+candidate); template != nil {
			return template
		}
	}
	return nil
}

// gitEnvFiles is every env_file the compose files at root name, relative to root, that git does
// not track, sorted. Left out: the root `.env` (the `env` of a deployment), an optional one
// (`required: false`), a name with a variable, and a name leading out of the repository.
func gitEnvFiles(ctx context.Context, root string) []GitEnvFileView {
	files, err := gitComposeFiles(root, filepath.Join(root, ".env"))
	if err != nil {
		return nil
	}

	// compose resolves an env_file against the project directory, the first file's folder
	project := filepath.Dir(files[0])
	names := map[string]bool{}
	for _, file := range files {
		buf, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var parsed struct {
			Services map[string]struct {
				EnvFile any `yaml:"env_file"`
			} `yaml:"services"`
		}
		if yaml.Unmarshal(buf, &parsed) != nil {
			continue
		}
		for _, service := range parsed.Services {
			for _, name := range gitEnvFileNames(service.EnvFile) {
				rel, err := filepath.Rel(root, filepath.Join(project, filepath.FromSlash(name)))
				if err != nil {
					continue
				}
				if rel = filepath.ToSlash(rel); rel != ".env" && rel != ".." && !strings.HasPrefix(rel, "../") {
					names[rel] = true
				}
			}
		}
	}

	repo, err := os.OpenRoot(root)
	if err != nil {
		return nil
	}
	defer repo.Close()

	views := []GitEnvFileView{}
	for name := range names {
		if !gitEnvFileWritable(repo, name) {
			continue
		}
		if tracked, err := git.IsTracked(ctx, root, name); err != nil || tracked {
			continue
		}
		_, err := repo.Lstat(name)
		views = append(views, GitEnvFileView{Path: name, Template: gitEnvFileTemplate(repo, name), Exists: err == nil})
	}
	sort.Slice(views, func(i, j int) bool { return views[i].Path < views[j].Path })

	return views
}

// gitEnvFileNames is what one service's env_file names: a string, a list of strings, or a list
// of `{path, required}`.
func gitEnvFileNames(value any) []string {
	var entries []any
	switch v := value.(type) {
	case string:
		entries = []any{v}
	case []any:
		entries = v
	}

	var names []string
	for _, entry := range entries {
		name, required := "", true
		switch e := entry.(type) {
		case string:
			name = e
		case map[string]any:
			name, _ = e["path"].(string)
			if r, ok := e["required"].(bool); ok {
				required = r
			}
		}
		if !required || name == "" || strings.Contains(name, "$") || path.IsAbs(name) || filepath.IsAbs(name) {
			continue
		}
		names = append(names, path.Clean(filepath.ToSlash(name)))
	}
	return names
}

// gitEnvFileWritable reports whether name, relative to the repository, may be written: nothing
// of git's own (.git), no folder on the way that is a link (a committed `alias -> .` would
// make a tracked file look untracked to git), and the file itself regular or absent.
func gitEnvFileWritable(repo *os.Root, name string) bool {
	parts := strings.Split(name, "/")
	for i, part := range parts {
		if strings.EqualFold(part, ".git") {
			return false
		}
		info, err := repo.Lstat(strings.Join(parts[:i+1], "/"))
		if errors.Is(err, os.ErrNotExist) {
			return true // created as plain folders
		}
		if err != nil || info.Mode()&os.ModeSymlink != 0 || (i < len(parts)-1 && !info.IsDir()) || (i == len(parts)-1 && !info.Mode().IsRegular()) {
			return false
		}
	}
	return true
}

// checkGitEnvFiles refuses files, by path the env_files a first deployment writes, unless each
// is one gitEnvFiles offers, in dotenv syntax. The caller holds the app.
func checkGitEnvFiles(ctx context.Context, st *gitApp, files map[string]string) error {
	if len(files) == 0 {
		return nil
	}
	if st.Deployed != nil {
		return GitRequestError("env files are written with the first deployment only")
	}

	offered := map[string]bool{}
	for _, file := range gitEnvFiles(ctx, st.Dir) {
		offered[file.Path] = true
	}
	for path, text := range files {
		if !offered[path] {
			return GitRequestError(fmt.Sprintf("%s is not an env_file of the app that git does not track", path))
		}
		// syntax only: a container's env_file may set TZ, PUID or anything else
		if _, err := dotenv.ParseWithLookup(bytes.NewReader([]byte(text)), func(string) (string, bool) { return "", false }); err != nil {
			return GitRequestError(fmt.Sprintf("%s: %v", path, err))
		}
	}
	return nil
}

// writeGitEnvFiles writes files checkGitEnvFiles let through, mode 0600; a file already there
// (a deployment that failed on one of its values) is written again.
func writeGitEnvFiles(st *gitApp, files map[string]string) error {
	if len(files) == 0 {
		return nil
	}
	repo, err := os.OpenRoot(st.Dir)
	if err != nil {
		return err
	}
	defer repo.Close()

	for name, text := range files {
		if !gitEnvFileWritable(repo, name) {
			return GitRequestError(fmt.Sprintf("%s cannot be written", name))
		}
		if dir := path.Dir(name); dir != "." {
			if err := repo.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
		// the root keeps a committed link from leading the write out of the repository
		file, err := repo.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		// a file already there keeps its mode otherwise
		err = file.Chmod(0o600)
		if err == nil {
			_, err = file.WriteString(text)
		}
		if cerr := file.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}

	return nil
}
