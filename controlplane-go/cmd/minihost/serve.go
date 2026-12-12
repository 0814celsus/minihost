package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"minihost/internal/apps"
	"minihost/internal/config"
	"minihost/internal/core"
	"minihost/internal/crypt"
	"minihost/internal/deploy"
	"minihost/internal/docker"
	"minihost/internal/jobs"
	"minihost/internal/reports"
	"minihost/internal/store"
	"minihost/internal/web"
)

const (
	pollInterval    = time.Minute
	shutdownTimeout = 8 * time.Second // Docker kills the container after 10
)

func serve(listen string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return withDB(func(cfg *config.Config, db *store.DB) error {
		if cfg.SecretKey == "change-me" {
			slog.Warn("PLATFORM_SECRET_KEY isn't set: anyone can forge sessions")
		}
		engine, err := docker.New(cfg.DockerNetwork, cfg.Timezone)
		if err != nil {
			return err
		}
		return controlPlane(ctx, &core.Core{Cfg: cfg, DB: db, Box: crypt.NewBox(cfg.SecretKey), Docker: engine}, listen)
	})
}

// controlPlane runs until ctx is done. Job and app containers go on without it;
// the next process picks them up again.
func controlPlane(ctx context.Context, c *core.Core, listen string) error {
	a, r := apps.New(c), &reports.Service{Core: c}
	j := jobs.New(c, r)
	d := deploy.New(c, a, j, r)

	// Put things right before the first request: what a restart interrupted, and
	// containers that ended in the meantime.
	if err := c.Docker.EnsureNetwork(ctx); err != nil {
		return fmt.Errorf("docker network %s: %w", c.Cfg.DockerNetwork, err)
	}
	if err := d.Reconcile(); err != nil {
		return err
	}
	if err := a.Reconcile(ctx); err != nil {
		return err
	}
	if err := j.Reconcile(ctx); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}

	core.Go("scheduler", func() { j.RunScheduler(ctx) })
	core.Go("reaper", func() { every(ctx, "reaper", time.Duration(c.Cfg.ReaperInterval)*time.Second, a.Reap) })
	core.Go("poller", func() { every(ctx, "poller", pollInterval, d.Poll) })

	site := web.New(c, a, j, d, r)
	srv := &http.Server{Handler: site, ReadHeaderTimeout: 20 * time.Second, IdleTimeout: 2 * time.Minute,
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn)}
	srv.RegisterOnShutdown(site.Close)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	slog.Info("miniHost is running", "address", ln.Addr().String(), "root", c.Cfg.Root)
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	limit, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(limit); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

// every runs a task periodically, for the first time after one interval.
func every(ctx context.Context, name string, interval time.Duration, task func(context.Context) error) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		core.Protect(name, func() {
			if err := task(ctx); err != nil && ctx.Err() == nil {
				slog.Error("periodic task failed", "task", name, "error", err)
			}
		})
	}
}

func healthcheck(base string) error {
	res, err := (&http.Client{Timeout: 4 * time.Second}).Get(base + "/healthz")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New(res.Status)
	}
	return nil
}
