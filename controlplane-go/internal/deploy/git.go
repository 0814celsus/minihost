package deploy

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"minihost/internal/core"
	"minihost/internal/store"
)

// GitError is git's own message about what went wrong.
type GitError struct{ msg string }

func (e *GitError) Error() string { return e.msg }

// gitEnv returns the environment for git commands on the project's repository
// and a function that cleans up after them. Credentials are never put in URLs,
// command lines or logs: tokens go through an HTTP Authorization header, SSH
// deploy keys through a temporary key file.
func gitEnv(c *core.Core, p *store.Project) (env []string, cleanup func(), err error) {
	env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cleanup = func() {}
	if p.GitTokenEnc != "" {
		token, err := c.Box.Decrypt(string(p.GitTokenEnc))
		if err != nil {
			return nil, nil, err
		}
		user := string(p.GitUsername)
		if user == "" {
			user = "git"
		}
		env = append(env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+token)))
	}
	if p.SSHKeyEnc != "" {
		key, err := c.Box.Decrypt(string(p.SSHKeyEnc))
		if err != nil {
			return nil, nil, err
		}
		f, err := os.CreateTemp("", "deploykey-") // readable by us only
		if err != nil {
			return nil, nil, err
		}
		cleanup = func() { _ = os.Remove(f.Name()) }
		_, err = f.WriteString(strings.TrimSpace(strings.ReplaceAll(key, "\r\n", "\n")) + "\n")
		if err := errors.Join(err, f.Close()); err != nil {
			cleanup()
			return nil, nil, err
		}
		env = append(env, "GIT_SSH_COMMAND=ssh -i "+f.Name()+" -o IdentitiesOnly=yes -o StrictHostKeyChecking=accept-new "+
			"-o UserKnownHostsFile="+filepath.Join(c.Cfg.Root, "known_hosts"))
	}
	return env, cleanup, nil
}

func git(ctx context.Context, env []string, dir string, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env, cmd.Dir = env, dir
	cmd.WaitDelay = 10 * time.Second // a child of git may keep the pipes open
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", &GitError{"git timed out after " + timeout.String()}
	}
	if err != nil {
		for _, msg := range []string{stderr.String(), stdout.String(), err.Error()} {
			if msg = strings.TrimSpace(msg); msg != "" {
				return "", &GitError{msg}
			}
		}
	}
	return strings.TrimSpace(stdout.String()), nil
}

// clone checks out the head of the project's branch into dest.
func clone(ctx context.Context, c *core.Core, p *store.Project, dest string) (sha, subject string, err error) {
	env, cleanup, err := gitEnv(c, p)
	if err != nil {
		return "", "", err
	}
	defer cleanup()
	const timeout = 5 * time.Minute
	if _, err := git(ctx, env, "", timeout, "clone", "--depth", "1", "--branch", p.Branch, "--single-branch", "--",
		p.GitURL, dest); err != nil {
		return "", "", err
	}
	if sha, err = git(ctx, env, dest, timeout, "rev-parse", "HEAD"); err != nil {
		return "", "", err
	}
	subject, err = git(ctx, env, dest, timeout, "log", "-1", "--format=%s")
	return sha, subject, err
}

// remoteHead is the commit the project's branch points to, "" if there is no
// such branch.
func remoteHead(ctx context.Context, c *core.Core, p *store.Project) (string, error) {
	env, cleanup, err := gitEnv(c, p)
	if err != nil {
		return "", err
	}
	defer cleanup()
	out, err := git(ctx, env, "", time.Minute, "ls-remote", "--", p.GitURL, "refs/heads/"+p.Branch)
	if err != nil || out == "" {
		return "", err
	}
	return strings.Fields(out)[0], nil
}
