package deploy

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"

	"minihost/internal/config"
	"minihost/internal/core"
	"minihost/internal/docker"
)

const (
	generatedDockerfile = ".platform.Dockerfile"
	defaultDockerignore = `.git
.Rproj.user
.Rhistory
renv/library
renv/staging
.venv
**/__pycache__
**/.ipynb_checkpoints
_site
_freeze
`
)

//go:embed dockerfiles
var dockerfileFS embed.FS

var dockerfiles = template.Must(template.ParseFS(dockerfileFS, "dockerfiles/*"))

// BuildError means `docker build` failed; its output is in the log.
type BuildError struct{ code int }

func (e *BuildError) Error() string {
	return fmt.Sprintf("docker build failed with exit code %d", e.code)
}

// isFile reports whether the repository has this file; a symbolic link that leads
// out of the repository doesn't count.
func isFile(repo, name string) bool {
	root, err := os.OpenRoot(repo)
	if err != nil {
		return false
	}
	defer root.Close()
	info, err := root.Stat(name)
	return err == nil && info.Mode().IsRegular()
}

// dockerfile generates the Dockerfile for a project from the dependency files it
// has.
func dockerfile(cfg *config.Config, runtime, repo string) (string, error) {
	has := func(name string) bool { return isFile(repo, name) }
	data := map[string]any{
		"BaseImage": cfg.PyBaseImage, "UVLock": has("uv.lock") && has("pyproject.toml"), "Pyproject": has("pyproject.toml"),
		"Requirements": has("requirements.txt"), "RenvLock": has("renv.lock"), "Description": has("DESCRIPTION"),
	}
	if runtime == "r" {
		data["BaseImage"] = cfg.RBaseImage
	}
	var b strings.Builder
	err := dockerfiles.ExecuteTemplate(&b, runtime+".Dockerfile", data)
	return b.String(), err
}

// prepare writes the generated Dockerfile (unless the repo has one) and returns
// its name.
func prepare(cfg *config.Config, runtime, repo string) (string, error) {
	ignore := filepath.Join(repo, ".dockerignore")
	if _, err := os.Lstat(ignore); errors.Is(err, fs.ErrNotExist) {
		if err := os.WriteFile(ignore, []byte(defaultDockerignore), 0o644); err != nil {
			return "", err
		}
	}
	if isFile(repo, "Dockerfile") {
		return "Dockerfile", nil
	}
	text, err := dockerfile(cfg, runtime, repo)
	if err != nil {
		return "", err
	}
	// Don't write through a link the repository may contain under this name.
	target := filepath.Join(repo, generatedDockerfile)
	if err := os.RemoveAll(target); err != nil {
		return "", err
	}
	return generatedDockerfile, os.WriteFile(target, []byte(text), 0o644)
}

// build runs the docker CLI (for BuildKit), with its output in the log.
func build(ctx context.Context, project, repo, dockerfile, tag, log string) error {
	out, err := core.OpenLog(log)
	if err != nil {
		return err
	}
	defer out.Close()
	cmd := exec.CommandContext(ctx, "docker", "build", "--progress=plain", "-f", filepath.Join(repo, dockerfile),
		"-t", tag, "--label", docker.LabelProject+"="+project, repo)
	fmt.Fprintf(out, "$ %s\n", strings.Join(cmd.Args, " "))
	cmd.Stdout, cmd.Stderr = out, out
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return &BuildError{exit.ExitCode()}
	}
	return err
}
