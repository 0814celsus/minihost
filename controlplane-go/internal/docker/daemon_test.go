package docker_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"

	"minihost/internal/docker"
)

// TestDaemon uses the real Docker daemon. It only runs with MINIHOST_TEST_IMAGE
// set to a local image that has bash, e.g. platform/py-base:latest. Its
// containers have a kind and a network of their own, so a miniHost on the same
// machine ignores them.
func TestDaemon(t *testing.T) {
	img := os.Getenv("MINIHOST_TEST_IMAGE")
	if img == "" {
		t.Skip("MINIHOST_TEST_IMAGE isn't set")
	}
	const (
		kind    = "test"
		project = "minihost-selftest"
		network = "minihost-selftest"
	)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	c, err := docker.New(network, "Europe/Vienna")
	must(err)
	must(c.EnsureNetwork(ctx))
	must(c.EnsureNetwork(ctx)) // exists already
	t.Cleanup(func() {
		ctx := context.Background()
		left, _ := c.List(ctx, kind, project, false)
		for _, x := range left {
			_ = c.Remove(ctx, x.ID)
		}
		if api, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation()); err == nil {
			_ = api.NetworkRemove(ctx, network)
		}
	})
	if ok, err := c.ImageExists(ctx, img); !ok || err != nil {
		t.Fatalf("image %s: %v %v", img, ok, err)
	}
	if ok, err := c.ImageExists(ctx, "minihost-selftest/nope:latest"); ok || err != nil {
		t.Fatal(ok, err)
	}
	dir := t.TempDir()
	must(os.Chmod(dir, 0o777))
	spec := func(script string) docker.Spec {
		return docker.Spec{Kind: kind, Project: project, Image: img, Command: []string{"bash", "-c", script}, Memory: "128m", CPUs: 0.5,
			Env: map[string]string{"GREETING": "hä"}, Mounts: map[string]string{dir: "/data"}, Labels: map[string]string{docker.LabelRunID: "7"}}
	}
	result := func(script string, timeout time.Duration) (docker.Result, string) {
		t.Helper()
		id, err := c.Start(ctx, spec(script))
		must(err)
		var log strings.Builder
		res, err := docker.RunToEnd(ctx, c, id, &log, time.Now().Add(timeout), time.Time{})
		must(err)
		must(c.Remove(ctx, id))
		return res, log.String()
	}

	res, log := result(`echo "$GREETING $PLATFORM_PROJECT $TZ"; echo problem >&2; echo data > /data/file; exit 3`, time.Minute)
	if res.ExitCode == nil || *res.ExitCode != 3 || res.TimedOut || !strings.Contains(log, "hä "+project+" Europe/Vienna\n") ||
		!strings.Contains(log, "problem\n") {
		t.Errorf("%+v %q", res, log)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "file")); err != nil || string(data) != "data\n" {
		t.Error(string(data), err)
	}
	if res, _ := result("sleep 60", 500*time.Millisecond); !res.TimedOut || res.OK() {
		t.Errorf("%+v", res)
	}

	res, log = result(`grep NoNewPrivs /proc/self/status; cat /sys/fs/cgroup/pids.max`, time.Minute)
	if !res.OK() || !strings.Contains(log, "NoNewPrivs:\t1") || !strings.Contains(log, "4096") {
		t.Errorf("%+v %q", res, log)
	}

	// containers can't reach each other, but the host can reach them
	listening := spec("sleep 60")
	listening.Command = []string{"python3", "-m", "http.server", "8080"}
	server, err := c.Start(ctx, listening)
	must(err)
	details, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	must(err)
	info, err := details.ContainerInspect(ctx, server)
	must(err)
	address := info.NetworkSettings.Networks[network].IPAddress
	reached := false
	for range 50 {
		if conn, err := net.DialTimeout("tcp", address+":8080", time.Second); err == nil {
			_ = conn.Close()
			reached = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !reached {
		t.Error("the host can't reach the container")
	}
	if res, log := result("timeout 3 bash -c 'exec 3<>/dev/tcp/"+address+"/8080' && echo reached", time.Minute); res.OK() || strings.Contains(log, "reached") {
		t.Errorf("containers can reach each other: %+v %q", res, log)
	}
	must(c.Remove(ctx, server))

	// an image that brings its own routes
	api, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	must(err)
	const hostile = "minihost-selftest/hostile:latest"
	base, err := c.Start(ctx, spec("true"))
	must(err)
	_, err = api.ContainerCommit(ctx, base, container.CommitOptions{Reference: hostile, Changes: []string{"LABEL Traefik.enable=true"}})
	must(err)
	t.Cleanup(func() { _ = c.RemoveImage(context.Background(), hostile) })
	must(c.Remove(ctx, base))
	bad := spec("true")
	bad.Image = hostile
	if _, err := c.Start(ctx, bad); err == nil || !strings.Contains(err.Error(), "Traefik") {
		t.Errorf("started an image with labels for Traefik: %v", err)
	}

	s := spec("echo up; sleep 60")
	s.Name, s.HealthPort = "minihost-selftest", 1 // nothing listens there
	id, err := c.Start(ctx, s)
	must(err)
	if _, err := c.Start(ctx, s); err == nil {
		t.Error("two containers of the same name")
	}
	list, err := c.List(ctx, kind, project, true)
	must(err)
	if len(list) != 1 || list[0].ID != id || !list[0].Running || list[0].Project() != project || list[0].Labels[docker.LabelRunID] != "7" {
		t.Errorf("%+v", list)
	}
	if h, err := c.Health(ctx, id); err != nil || h != docker.Starting {
		t.Error(h, err)
	}
	if at, err := c.StartedAt(ctx, id); err != nil || time.Since(at) > time.Minute || time.Since(at) < 0 {
		t.Error(at, err)
	}
	if _, err := c.NetworkBytes(ctx, id); err != nil {
		t.Error(err)
	}
	if text, err := c.Logs(ctx, id, 10); err != nil || !strings.Contains(string(text), "up\n") {
		t.Errorf("%q %v", text, err)
	}
	must(c.Kill(ctx, id))
	if code, err := c.Wait(ctx, id); err != nil || code != 137 {
		t.Error(code, err)
	}
	if h, err := c.Health(ctx, id); err != nil || h != docker.Exited {
		t.Error(h, err)
	}
	must(c.Remove(ctx, id))
	must(c.Remove(ctx, id)) // gone already
	if _, err := c.Health(ctx, id); !docker.IsNotFound(err) {
		t.Error(err)
	}
}
