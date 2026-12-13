// Package docker runs the platform's containers.
package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"

	"minihost/internal/units"
)

// Labels on the containers and images the platform owns.
const (
	LabelProject = "platform.project"
	LabelKind    = "platform.kind"
	LabelRunID   = "platform.run_id"
)

// Kinds of containers.
const (
	KindApp    = "app"
	KindJob    = "job"
	KindRender = "render"
)

// Health of an app container.
const (
	Starting  = "starting"
	Healthy   = "healthy"
	Unhealthy = "unhealthy"
	Exited    = "exited"
)

// Container is one the platform owns.
type Container struct {
	ID      string
	Labels  map[string]string
	Running bool
}

func (c Container) Project() string { return c.Labels[LabelProject] }

// Spec describes a container to start.
type Spec struct {
	Name    string // optional
	Project string
	Kind    string
	Labels  map[string]string // in addition to project and kind
	Image   string
	Command []string
	Env     map[string]string
	Mounts  map[string]string // host path -> container path, writable
	Memory  string
	CPUs    float64
	// HealthPort adds a health check that the port accepts connections; 0 = none.
	HealthPort int
}

// Engine is what the platform needs from Docker. Operations on a container that
// is gone return an error for which IsNotFound is true, except Remove.
type Engine interface {
	EnsureNetwork(ctx context.Context) error
	// List finds the platform's containers; project "" means all projects.
	List(ctx context.Context, kind, project string, runningOnly bool) ([]Container, error)
	// Start creates and starts a container and returns its id.
	Start(ctx context.Context, spec Spec) (string, error)
	// Follow copies a container's output to w until it exits.
	Follow(ctx context.Context, id string, w io.Writer, since time.Time) error
	// Logs returns the output so far with timestamps; tail 0 means all of it.
	Logs(ctx context.Context, id string, tail int) ([]byte, error)
	// Wait blocks until the container has exited and returns its exit code.
	Wait(ctx context.Context, id string) (int, error)
	Kill(ctx context.Context, id string) error
	Remove(ctx context.Context, id string) error
	Health(ctx context.Context, id string) (string, error)
	StartedAt(ctx context.Context, id string) (time.Time, error)
	// NetworkBytes is the traffic in and out since the container started.
	NetworkBytes(ctx context.Context, id string) (uint64, error)
	ImageExists(ctx context.Context, tag string) (bool, error)
	// Images lists the tags of each of a project's images (the id if untagged).
	Images(ctx context.Context, project string) ([][]string, error)
	RemoveImage(ctx context.Context, ref string) error
}

// IsNotFound reports whether the container or image doesn't exist (any more).
func IsNotFound(err error) bool { return errdefs.IsNotFound(err) }

// callTimeout bounds every call except the ones that wait for a container.
const callTimeout = 2 * time.Minute

// maxProcesses (and threads) of a container, so that one can't use up the host's.
const maxProcesses = 4096

// Client is the Engine of the host's Docker daemon.
type Client struct {
	api      *client.Client
	network  string
	timezone string
}

// New connects to the daemon given by the DOCKER_* environment variables.
func New(networkName, timezone string) (*Client, error) {
	api, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, err
	}
	return &Client{api: api, network: networkName, timezone: timezone}, nil
}

// betweenContainers is the option of a Docker network that lets its containers
// reach each other. With "false", only the host can reach them, and they can only
// reach what is outside.
const betweenContainers = "com.docker.network.bridge.enable_icc"

// EnsureNetwork creates the network for the containers of all projects. They run
// code of different people, so it keeps them apart. The host can reach them, which
// is why Traefik is on the host's network.
func (c *Client) EnsureNetwork(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	existing, err := c.api.NetworkInspect(ctx, c.network, network.InspectOptions{})
	if IsNotFound(err) {
		_, err = c.api.NetworkCreate(ctx, c.network, network.CreateOptions{Driver: "bridge", Options: map[string]string{betweenContainers: "false"}})
		return err
	}
	if err == nil && existing.Options[betweenContainers] != "false" {
		slog.Warn("apps and jobs can reach each other on this Docker network; remove it while no app or job runs, then miniHost creates it anew",
			"network", c.network)
	}
	return err
}

func (c *Client) List(ctx context.Context, kind, project string, runningOnly bool) ([]Container, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	f := filters.NewArgs(filters.Arg("label", LabelKind+"="+kind))
	if project != "" {
		f.Add("label", LabelProject+"="+project)
	}
	list, err := c.api.ContainerList(ctx, container.ListOptions{All: !runningOnly, Filters: f})
	if err != nil {
		return nil, err
	}
	out := make([]Container, len(list))
	for i, s := range list {
		out[i] = Container{ID: s.ID, Labels: s.Labels, Running: s.State == "running"}
	}
	return out, nil
}

func (c *Client) Start(ctx context.Context, spec Spec) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	memory, err := units.MemoryBytes(spec.Memory)
	if err != nil {
		return "", err
	}
	labels := map[string]string{}
	maps.Copy(labels, spec.Labels)
	labels[LabelProject], labels[LabelKind] = spec.Project, spec.Kind

	env := map[string]string{"PLATFORM_PROJECT": spec.Project, "TZ": c.timezone}
	maps.Copy(env, spec.Env)
	cfg := &container.Config{Image: spec.Image, Cmd: spec.Command, Labels: labels, WorkingDir: "/app"}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		cfg.Env = append(cfg.Env, k+"="+env[k])
	}
	if spec.HealthPort != 0 {
		cfg.Healthcheck = &container.HealthConfig{
			Test:     []string{"CMD", "bash", "-c", "exec 3<>/dev/tcp/127.0.0.1/" + strconv.Itoa(spec.HealthPort)},
			Interval: 3 * time.Second, Timeout: 2 * time.Second, Retries: 3,
		}
	}
	if err := c.checkImage(ctx, spec.Image); err != nil {
		return "", err
	}
	useInit, pids := true, int64(maxProcesses)
	host := &container.HostConfig{
		NetworkMode: container.NetworkMode(c.network),
		Init:        &useInit,
		Resources:   container.Resources{Memory: memory, NanoCPUs: int64(spec.CPUs * 1e9), PidsLimit: &pids},
		// No way up from the image's user, and no forged packets on the bridge that
		// all containers are on.
		SecurityOpt: []string{"no-new-privileges"},
		CapDrop:     []string{"NET_RAW", "MKNOD"},
	}
	if spec.Kind == KindApp { // may run for weeks; the output of the others is kept in files
		host.LogConfig = container.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "50m", "max-file": "3"}}
	}
	for _, src := range slices.Sorted(maps.Keys(spec.Mounts)) {
		host.Binds = append(host.Binds, src+":"+spec.Mounts[src]+":rw")
	}
	created, err := c.api.ContainerCreate(ctx, cfg, host, nil, nil, spec.Name)
	if err != nil {
		return "", err
	}
	if err := c.api.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		if rmErr := c.Remove(context.WithoutCancel(ctx), created.ID); rmErr != nil {
			slog.Warn("removing a container that didn't start", "container", created.ID, "error", rmErr)
		}
		return "", err
	}
	return created.ID, nil
}

// routeLabels is how Traefik's labels begin.
const routeLabels = "traefik."

// checkImage refuses images that bring labels for Traefik. Containers inherit
// their image's labels, so a project's own Dockerfile could otherwise set up routes:
// past the login, or in place of another project's app.
func (c *Client) checkImage(ctx context.Context, ref string) error {
	img, err := c.api.ImageInspect(ctx, ref)
	if err != nil {
		return err
	}
	if img.Config == nil {
		return nil
	}
	for label := range img.Config.Labels {
		if strings.HasPrefix(strings.ToLower(label), routeLabels) {
			return fmt.Errorf("the image has the label %q; labels for Traefik aren't allowed, remove it from the Dockerfile", label)
		}
	}
	return nil
}

func (c *Client) Follow(ctx context.Context, id string, w io.Writer, since time.Time) error {
	opts := container.LogsOptions{ShowStdout: true, ShowStderr: true, Follow: true}
	if !since.IsZero() {
		opts.Since = strconv.FormatInt(since.Unix(), 10)
	}
	r, err := c.api.ContainerLogs(ctx, id, opts)
	if err != nil {
		return err
	}
	defer r.Close()
	_, err = stdcopy.StdCopy(w, w, r)
	return err
}

func (c *Client) Logs(ctx context.Context, id string, tail int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	opts := container.LogsOptions{ShowStdout: true, ShowStderr: true, Timestamps: true}
	if tail > 0 {
		opts.Tail = strconv.Itoa(tail)
	}
	r, err := c.api.ContainerLogs(ctx, id, opts)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var buf bytes.Buffer
	_, err = stdcopy.StdCopy(&buf, &buf, r)
	return buf.Bytes(), err
}

func (c *Client) Wait(ctx context.Context, id string) (int, error) {
	done, errs := c.api.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	select {
	case res := <-done:
		if res.Error != nil {
			return int(res.StatusCode), errors.New(res.Error.Message)
		}
		return int(res.StatusCode), nil
	case err := <-errs:
		return 0, err
	}
}

func (c *Client) Kill(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return c.api.ContainerKill(ctx, id, "KILL")
}

func (c *Client) Remove(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := c.api.ContainerRemove(ctx, id, container.RemoveOptions{Force: true})
	if IsNotFound(err) {
		return nil
	}
	return err
}

func (c *Client) inspect(ctx context.Context, id string) (*container.State, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	res, err := c.api.ContainerInspect(ctx, id)
	if err != nil {
		return nil, err
	}
	if res.ContainerJSONBase == nil || res.State == nil {
		return nil, fmt.Errorf("container %s: docker returned no state", id)
	}
	return res.State, nil
}

func (c *Client) Health(ctx context.Context, id string) (string, error) {
	state, err := c.inspect(ctx, id)
	switch {
	case err != nil:
		return "", err
	case !state.Running:
		return Exited, nil
	case state.Health == nil:
		return Starting, nil
	}
	return state.Health.Status, nil
}

func (c *Client) StartedAt(ctx context.Context, id string) (time.Time, error) {
	state, err := c.inspect(ctx, id)
	if err != nil {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339Nano, state.StartedAt)
}

func (c *Client) NetworkBytes(ctx context.Context, id string) (uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	res, err := c.api.ContainerStatsOneShot(ctx, id)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	var stats container.StatsResponse
	if err := json.NewDecoder(res.Body).Decode(&stats); err != nil {
		return 0, err
	}
	var total uint64
	for _, n := range stats.Networks {
		total += n.RxBytes + n.TxBytes
	}
	return total, nil
}

func (c *Client) ImageExists(ctx context.Context, tag string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	_, err := c.api.ImageInspect(ctx, tag)
	if IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (c *Client) Images(ctx context.Context, project string) ([][]string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	list, err := c.api.ImageList(ctx, image.ListOptions{Filters: filters.NewArgs(filters.Arg("label", LabelProject+"="+project))})
	if err != nil {
		return nil, err
	}
	out := make([][]string, len(list))
	for i, img := range list {
		out[i] = img.RepoTags
		if len(img.RepoTags) == 0 {
			out[i] = []string{img.ID}
		}
	}
	return out, nil
}

func (c *Client) RemoveImage(ctx context.Context, ref string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	_, err := c.api.ImageRemove(ctx, ref, image.RemoveOptions{PruneChildren: true})
	return err
}

// Result is how a job or render container ended.
type Result struct {
	ExitCode *int // nil if unknown, e.g. because the container disappeared
	TimedOut bool
}

func (r Result) OK() bool { return r.ExitCode != nil && *r.ExitCode == 0 && !r.TimedOut }

// RunToEnd copies a container's output to w until it exits, killing it at the
// deadline, and removes it. since skips output captured before a restart.
func RunToEnd(ctx context.Context, e Engine, id string, w io.Writer, deadline, since time.Time) (Result, error) {
	timedOut, killed := false, make(chan struct{})
	killer := time.AfterFunc(time.Until(deadline), func() {
		defer close(killed)
		// a container that just finished by itself can't be killed and didn't time out
		if err := e.Kill(ctx, id); err == nil {
			timedOut = true
		} else if !IsNotFound(err) {
			slog.Warn("killing a container at its deadline", "container", id, "error", err)
		}
	})
	defer func() {
		if err := e.Remove(ctx, id); err != nil {
			slog.Warn("removing a finished container", "container", id, "error", err)
		}
	}()

	if err := e.Follow(ctx, id, w, since); err != nil && !IsNotFound(err) {
		// the exit code matters more than the output: keep waiting for it
		slog.Warn("reading container output", "container", id, "error", err)
	}
	code, err := e.Wait(ctx, id)
	if !killer.Stop() {
		<-killed // the container may be gone before Kill has returned
	}
	if IsNotFound(err) {
		return Result{TimedOut: timedOut}, nil
	}
	if err != nil {
		return Result{TimedOut: timedOut}, err
	}
	if timedOut {
		_, _ = io.WriteString(w, "\n[miniHost] killed: exceeded timeout\n")
	}
	return Result{ExitCode: &code, TimedOut: timedOut}, nil
}
