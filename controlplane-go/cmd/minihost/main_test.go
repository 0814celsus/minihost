package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"minihost/internal/auth"
	"minihost/internal/coretest"
	"minihost/internal/crypt"
	"minihost/internal/store"
)

var must = coretest.Must

func command(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(args, &out)
	return out.String(), err
}

func TestAccounts(t *testing.T) {
	c, _ := coretest.New(t) // sets PLATFORM_ROOT
	t.Setenv("PLATFORM_NEW_PASSWORD", "a-good-password")
	if out, err := command(t, "create-user", "bob", "--admin"); err != nil || out != "Created admin bob.\n" {
		t.Fatal(out, err)
	}
	if out, err := command(t, "create-user", "vic"); err != nil || out != "Created user vic.\n" {
		t.Fatal(out, err)
	}
	for _, args := range [][]string{{"create-user", "bob"}, {"set-password", "nobody"}, {"create-token", "vic", "x"}, {"create-token", "nobody", "x"}} {
		var wrong usageError
		if _, err := command(t, args...); err == nil || errors.As(err, &wrong) {
			t.Errorf("%v: %v", args, err)
		}
	}
	bob, err := store.UserByName(c.DB, "bob")
	must(t, err)
	if !bob.IsAdmin || !crypt.VerifyPassword(string(bob.PasswordHash), "a-good-password") {
		t.Errorf("%+v", bob)
	}
	t.Setenv("PLATFORM_NEW_PASSWORD", "another-password")
	_, err = command(t, "set-password", "bob")
	must(t, err)
	after, err := store.UserByName(c.DB, "bob")
	must(t, err)
	if after.SessionVersion != bob.SessionVersion+1 || !crypt.VerifyPassword(string(after.PasswordHash), "another-password") {
		t.Errorf("%+v", after)
	}
	t.Setenv("PLATFORM_NEW_PASSWORD", "short")
	if _, err := command(t, "set-password", "bob"); !errors.Is(err, crypt.ErrPasswordTooShort) {
		t.Error(err)
	}

	token, err := command(t, "create-token", "bob", "ci", "--days", "0")
	must(t, err)
	if u, err := auth.UserForToken(c.DB, strings.TrimSpace(token)); err != nil || u == nil || u.Username != "bob" {
		t.Error(u, err)
	}
	list, err := store.APITokens(c.DB, bob.ID)
	must(t, err)
	if len(list) != 1 || !list[0].ExpiresAt.IsZero() || list[0].Name != "ci" {
		t.Errorf("%+v", list)
	}
}

func TestWrongUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"nope"}, {"create-user"}, {"create-user", "a", "b"}, {"create-user", "a", "--nope"}, {"create-token", "a", "b", "--days", "x"},
		{"create-token", "a", "b", "--days", "-1"}, {"serve", "x"}} {
		var wrong usageError
		if _, err := command(t, args...); !errors.As(err, &wrong) {
			t.Errorf("%v: %v", args, err)
		}
	}
	if out, err := command(t, "help"); err != nil || !strings.Contains(out, "create-user") {
		t.Error(out, err)
	}
}

func TestBackup(t *testing.T) {
	c, _ := coretest.New(t)
	coretest.Project(t, c, "sales", "")
	write := func(path, text string) {
		path = filepath.Join(c.Cfg.Root, path)
		must(t, os.MkdirAll(filepath.Dir(path), 0o755))
		must(t, os.WriteFile(path, []byte(text), 0o640))
	}
	write("data/sales/numbers.csv", "1,2\n")
	write("sites/sales/releases/r1/index.html", "<h1>")
	write("logs/not-in-the-backup.log", "x")
	must(t, os.Symlink("releases/r1", filepath.Join(c.Cfg.Root, "sites/sales/current")))
	sock, err := net.Listen("unix", filepath.Join(c.Cfg.Root, "data/s")) // e.g. of a database in /data
	if err == nil {
		defer sock.Close()
	}

	dir := filepath.Join(t.TempDir(), "elsewhere")
	out, err := command(t, "backup", dir)
	must(t, err)
	archive := strings.TrimSpace(out)
	if files, _ := os.ReadDir(dir); len(files) != 1 || filepath.Join(dir, files[0].Name()) != archive {
		t.Fatalf("%v, not only %s", files, archive)
	}
	f, err := os.Open(archive)
	must(t, err)
	defer f.Close()
	zip, err := gzip.NewReader(f)
	must(t, err)
	got := map[string]string{}
	for r := tar.NewReader(zip); ; {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		data, err := io.ReadAll(r)
		must(t, err)
		got[h.Name] = string(data) + h.Linkname
	}
	if len(got["platform.sqlite"]) < 1000 || got["data/sales/numbers.csv"] != "1,2\n" || got["sites/sales/releases/r1/index.html"] != "<h1>" ||
		got["sites/sales/current"] != "releases/r1" {
		t.Errorf("%v", got)
	}
	for name := range got {
		if strings.HasPrefix(name, "logs") || name == "data/s" {
			t.Error(name)
		}
	}
	restored := filepath.Join(t.TempDir(), "platform.sqlite")
	must(t, os.WriteFile(restored, []byte(got["platform.sqlite"]), 0o600))
	db, err := store.Open(restored)
	must(t, err)
	defer db.Close()
	if p, err := store.ProjectByName(db, "sales"); err != nil || p == nil {
		t.Error(p, err)
	}
}

func TestServeStartsCleansUpAndStops(t *testing.T) {
	c, _ := coretest.New(t)
	p := coretest.Project(t, c, "sales", "")
	d := &store.Deployment{ProjectID: p.ID, Status: "building", Trigger: "manual"}
	must(t, store.InsertDeployment(c.DB, d))

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	address := probe.Addr().String()
	must(t, probe.Close())
	if err := healthcheck("http://" + address); err == nil {
		t.Fatal("healthy before it runs")
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- controlPlane(ctx, c, address) }()
	coretest.Eventually(t, "the server answers", func() bool { return healthcheck("http://"+address) == nil })
	after, err := store.DeploymentByID(c.DB, d.ID)
	must(t, err)
	if after.Status != store.Failed {
		t.Errorf("interrupted deployment: %s", after.Status)
	}
	started := time.Now()
	stop()
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("still running")
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("shutdown took %v", took)
	}
	if _, err := http.Get("http://" + address); err == nil {
		t.Error("still answering")
	}
}

func TestEvery(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	runs := make(chan int, 10)
	n := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		every(ctx, "test", time.Millisecond, func(context.Context) error {
			n++
			runs <- n
			switch n {
			case 1:
				return errors.New("goes on after an error")
			case 2:
				panic("and after a panic")
			case 3:
				stop()
			}
			return nil
		})
	}()
	for want := 1; want <= 3; want++ {
		if got := <-runs; got != want {
			t.Fatal(got)
		}
	}
	<-done
}
