// Package core holds what the app, job, report and deployment services share.
package core

import (
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"

	"minihost/internal/config"
	"minihost/internal/crypt"
	"minihost/internal/docker"
	"minihost/internal/manifest"
	"minihost/internal/store"
)

// Core is the platform's shared state.
type Core struct {
	Cfg    *config.Config
	DB     *store.DB
	Box    *crypt.Box
	Docker docker.Engine
}

// ProjectEnv is what a project's containers get as environment: the manifest's
// [env] values, overridden by the project's secrets.
func (c *Core) ProjectEnv(projectID int64, m *manifest.Manifest) (map[string]string, error) {
	env := map[string]string{}
	if m != nil {
		maps.Copy(env, m.Env)
	}
	secrets, err := store.Secrets(c.DB, projectID)
	if err != nil {
		return nil, err
	}
	for _, s := range secrets {
		if env[s.Key], err = c.Box.Decrypt(s.ValueEnc); err != nil {
			return nil, fmt.Errorf("secret %s: %w", s.Key, err)
		}
	}
	return env, nil
}

// DataDir is the project's persistent directory, mounted at /data in every
// container. It is created for the containers' unprivileged user.
func (c *Core) DataDir(project string) (string, error) {
	dir := filepath.Join(c.Cfg.DataDir(), project)
	if _, err := os.Stat(dir); err == nil {
		return dir, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, os.Chown(dir, c.Cfg.ContainerUID, c.Cfg.ContainerUID)
}

// Go runs fn in the background. A panic is logged instead of taking the whole
// control plane down.
func Go(name string, fn func()) {
	go Protect(name, fn)
}

// Protect runs fn and logs a panic.
func Protect(name string, fn func()) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("background task crashed", "task", name, "panic", p, "stack", string(debug.Stack()))
		}
	}()
	fn()
}

// Pool runs a limited number of tasks at a time; the others wait. Tasks aren't
// waited for at shutdown: job containers keep running, and the next process
// re-attaches to them.
type Pool struct {
	name  string
	slots chan struct{}
}

func NewPool(name string, size int) *Pool {
	return &Pool{name: name, slots: make(chan struct{}, size)}
}

func (p *Pool) Submit(fn func()) {
	Go(p.name, func() {
		p.slots <- struct{}{}
		defer func() { <-p.slots }()
		fn()
	})
}

// Locks is a set of mutexes by name.
type Locks struct {
	mu sync.Mutex
	m  map[string]*sync.Mutex
}

// Lock locks the mutex called name and returns the function that unlocks it.
func (l *Locks) Lock(name string) (unlock func()) {
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*sync.Mutex{}
	}
	lock, ok := l.m[name]
	if !ok {
		lock = &sync.Mutex{}
		l.m[name] = lock
	}
	l.mu.Unlock()
	lock.Lock()
	return lock.Unlock
}
