// Package coretest sets up a platform in a temporary directory for tests.
package coretest

import (
	"os"
	"testing"
	"time"

	"minihost/internal/config"
	"minihost/internal/core"
	"minihost/internal/crypt"
	"minihost/internal/docker/dockertest"
	"minihost/internal/store"
)

// New returns a platform with an empty database and a fake Docker.
func New(t *testing.T) (*core.Core, *dockertest.Engine) {
	t.Helper()
	t.Setenv("PLATFORM_ROOT", t.TempDir())
	t.Setenv("PLATFORM_SECRET_KEY", "test-secret")
	cfg, err := config.Load()
	Must(t, err)
	cfg.ContainerUID = os.Getuid() // chown to anyone else needs root
	Must(t, cfg.EnsureDirs())
	db, err := store.Open(cfg.DBPath())
	Must(t, err)
	t.Cleanup(func() { _ = db.Close() })
	engine := dockertest.New()
	return &core.Core{Cfg: cfg, DB: db, Box: crypt.NewBox(cfg.SecretKey), Docker: engine}, engine
}

// Must ends the test on an error.
func Must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Eventually waits until ok returns true.
func Eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting: %s", what)
}

// Project creates a project; with a manifest it also gets a live deployment.
func Project(t *testing.T, c *core.Core, name, manifestJSON string) *store.Project {
	t.Helper()
	p := &store.Project{Name: name, GitURL: "/nowhere.git", Branch: "main", WebhookSecret: "hooksecret", Visibility: store.Restricted}
	Must(t, store.InsertProject(c.DB, p))
	if manifestJSON != "" {
		d := &store.Deployment{ProjectID: p.ID, Status: store.Success, Trigger: "manual", CommitSHA: "abc123def456789",
			ImageTag: "img", ManifestJSON: store.Text(manifestJSON)}
		Must(t, store.InsertDeployment(c.DB, d))
		p.CurrentDeploymentID = store.ID(d.ID)
		Must(t, store.SetCurrentDeployment(c.DB, p.ID, p.CurrentDeploymentID))
	}
	return p
}
