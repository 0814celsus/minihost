// Package dockertest has an in-memory docker.Engine for tests.
package dockertest

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/containerd/errdefs"

	"minihost/internal/docker"
)

// Container is a fake container and its state.
type Container struct {
	docker.Container
	Spec    docker.Spec
	Health  string
	Started time.Time
	Bytes   uint64
	Output  string

	exit chan int
	done chan struct{}
	code int
}

// Engine is a fake daemon. Run decides what a started container does; without
// it, job and render containers exit with code 0 and apps become healthy.
type Engine struct {
	mu         sync.Mutex
	n          int
	containers map[string]*Container
	ImageTags  [][]string

	// Run is called by Start. It returns the output and exit code; with stay set the container keeps running until it is killed.
	Run func(c *Container) (output string, code int, stay bool)
}

func New() *Engine { return &Engine{containers: map[string]*Container{}} }

var errNotFound = fmt.Errorf("no such container: %w", errdefs.ErrNotFound)

func (e *Engine) get(id string) (*Container, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.containers[id]
	if !ok {
		return nil, errNotFound
	}
	return c, nil
}

// Started lists the specs of all containers ever started, in order.
func (e *Engine) Started() []docker.Spec {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []docker.Spec
	for i := 1; i <= e.n; i++ {
		if c := e.containers[fmt.Sprint("c", i)]; c != nil {
			out = append(out, c.Spec)
		}
	}
	return out
}

// Add registers a container that exists already, e.g. from before a restart.
func (e *Engine) Add(spec docker.Spec, running bool) *Container {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.n++
	labels := map[string]string{docker.LabelProject: spec.Project, docker.LabelKind: spec.Kind}
	for k, v := range spec.Labels {
		labels[k] = v
	}
	c := &Container{Container: docker.Container{ID: fmt.Sprint("c", e.n), Labels: labels, Running: running},
		Spec: spec, Health: docker.Healthy, Started: time.Now(), exit: make(chan int, 1), done: make(chan struct{})}
	e.containers[c.ID] = c
	if !running {
		close(c.done)
	} else {
		go func() {
			code := <-c.exit
			e.mu.Lock()
			defer e.mu.Unlock()
			c.code, c.Running = code, false
			close(c.done)
		}()
	}
	return c
}

// Exit makes a running container exit.
func (e *Engine) Exit(c *Container, code int) {
	select {
	case c.exit <- code:
	default:
	}
	<-c.done
}

// Update changes a container's state under the engine's lock.
func (e *Engine) Update(c *Container, fn func(*Container)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	fn(c)
}

// AddImage registers an image.
func (e *Engine) AddImage(tag string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ImageTags = append(e.ImageTags, []string{tag})
}

func (e *Engine) EnsureNetwork(context.Context) error { return nil }

func (e *Engine) List(_ context.Context, kind, project string, runningOnly bool) ([]docker.Container, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []docker.Container
	for _, c := range e.containers {
		if c.Labels[docker.LabelKind] == kind && (project == "" || c.Project() == project) && (c.Running || !runningOnly) {
			out = append(out, c.Container)
		}
	}
	slices.SortFunc(out, func(a, b docker.Container) int { return len(a.ID)*1000 - len(b.ID)*1000 + compare(a.ID, b.ID) })
	return out, nil
}

func compare(a, b string) int {
	if a < b {
		return -1
	}
	return 1
}

func (e *Engine) Start(_ context.Context, spec docker.Spec) (string, error) {
	c := e.Add(spec, true)
	run := e.Run
	if run == nil {
		run = func(c *Container) (string, int, bool) { return "", 0, c.Spec.Kind == docker.KindApp }
	}
	output, code, stay := run(c)
	e.Update(c, func(c *Container) { c.Output += output })
	if !stay {
		e.Exit(c, code)
	}
	return c.ID, nil
}

func (e *Engine) Follow(_ context.Context, id string, w io.Writer, _ time.Time) error {
	c, err := e.get(id)
	if err != nil {
		return err
	}
	<-c.done
	_, err = io.WriteString(w, c.Output)
	return err
}

func (e *Engine) Logs(_ context.Context, id string, _ int) ([]byte, error) {
	c, err := e.get(id)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return []byte(c.Output), nil
}

func (e *Engine) Wait(_ context.Context, id string) (int, error) {
	c, err := e.get(id)
	if err != nil {
		return 0, err
	}
	<-c.done
	return c.code, nil
}

func (e *Engine) Kill(_ context.Context, id string) error {
	c, err := e.get(id)
	if err != nil {
		return err
	}
	select {
	case <-c.done:
		return fmt.Errorf("container %s is not running", id)
	default:
	}
	e.Exit(c, 137)
	return nil
}

func (e *Engine) Remove(_ context.Context, id string) error {
	c, err := e.get(id)
	if err != nil {
		return nil
	}
	if func() bool { e.mu.Lock(); defer e.mu.Unlock(); return c.Running }() {
		e.Exit(c, 137)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.containers, id)
	return nil
}

func (e *Engine) Health(_ context.Context, id string) (string, error) {
	c, err := e.get(id)
	if err != nil {
		return "", err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !c.Running {
		return docker.Exited, nil
	}
	return c.Health, nil
}

func (e *Engine) StartedAt(_ context.Context, id string) (time.Time, error) {
	c, err := e.get(id)
	if err != nil {
		return time.Time{}, err
	}
	return c.Started, nil
}

func (e *Engine) NetworkBytes(_ context.Context, id string) (uint64, error) {
	c, err := e.get(id)
	if err != nil {
		return 0, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return c.Bytes, nil
}

func (e *Engine) ImageExists(_ context.Context, tag string) (bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.ContainsFunc(e.ImageTags, func(tags []string) bool { return slices.Contains(tags, tag) }), nil
}

func (e *Engine) Images(context.Context, string) ([][]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.ImageTags), nil
}

func (e *Engine) RemoveImage(_ context.Context, ref string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ImageTags = slices.DeleteFunc(e.ImageTags, func(tags []string) bool { return slices.Contains(tags, ref) })
	return nil
}
