package manifest

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"minihost/internal/config"
)

func cfg(t *testing.T) *config.Config {
	t.Helper()
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// testdata/manifests.json was written by the Python control plane: the same
// manifests, the same error messages.
func TestMatchesPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/manifests.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name, TOML, Error string
		Manifest          json.RawMessage
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	c := cfg(t)
	for _, tc := range cases {
		m, err := Parse(tc.TOML, c)
		if tc.Error != "" {
			var merr *Error
			if err == nil || !errors.As(err, &merr) || err.Error() != tc.Error {
				t.Errorf("%s: error %q, want %q", tc.Name, err, tc.Error)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.Name, err)
			continue
		}
		got, _ := json.Marshal(m)
		var a, b any
		_ = json.Unmarshal(got, &a)
		_ = json.Unmarshal(tc.Manifest, &b)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("%s:\n got %s\nwant %s", tc.Name, got, tc.Manifest)
		}
	}
}

func TestDocNames(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/misc.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct{ Docs, Slugs, Entries []string }
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	for i, p := range golden.Docs {
		d := Doc{Path: p}
		if d.Slug() != golden.Slugs[i] || d.EntryFile() != golden.Entries[i] {
			t.Errorf("%q: slug %q, entry %q; want %q, %q", p, d.Slug(), d.EntryFile(), golden.Slugs[i], golden.Entries[i])
		}
	}
}

func TestLoadChecksFiles(t *testing.T) {
	c := cfg(t)
	for _, tc := range []struct {
		name, toml string
		files      map[string]string
		msg        string
	}{
		{"no manifest", "", nil, "not found"},
		{"broken", "runtime = ", nil, "not valid TOML"},
		{"entrypoint missing", "runtime='python'\n[app]\nentrypoint='app.py'", nil, "does not exist"},
		{"entrypoint", "runtime='python'\n[app]\nentrypoint='app.py'", map[string]string{"app.py": ""}, ""},
		{"not marimo", "runtime='python'\n[[docs]]\npath='nb.py'", map[string]string{"nb.py": "print()"}, "not a marimo notebook"},
		{"marimo", "runtime='python'\n[[docs]]\npath='nb.py'", map[string]string{"nb.py": "app = marimo.App()"}, ""},
		{"file instead of directory", "runtime='r'\n[[docs]]\npath='site'", map[string]string{"site": ""}, "expected a file"},
		{"directory", "runtime='r'\n[[docs]]\npath='site'", map[string]string{"site/index.qmd": ""}, ""},
	} {
		dir := t.TempDir()
		if tc.toml != "" {
			tc.files = merge(tc.files, File, tc.toml)
		}
		for name, body := range tc.files {
			p := filepath.Join(dir, name)
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		_, err := Load(dir, c)
		if tc.msg == "" && err != nil || tc.msg != "" && (err == nil || !strings.Contains(err.Error(), tc.msg)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.msg)
		}
	}
}

func TestLoadStaysInTheRepository(t *testing.T) {
	c := cfg(t)
	outside := filepath.Join(t.TempDir(), "secret")
	write := func(dir, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(dir, name, target string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Dir(outside), "secret", "PLATFORM_SECRET_KEY = hunter2 marimo.App")
	rel, err := filepath.Rel(t.TempDir(), outside)
	if err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	link(repo, File, outside)
	if _, err := Load(repo, c); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("platform.toml: %v", err)
	}
	for _, target := range []string{outside, rel} {
		repo = t.TempDir()
		write(repo, File, "runtime='python'\n[[docs]]\npath='nb.py'")
		link(repo, "nb.py", target)
		if _, err := Load(repo, c); err == nil {
			t.Errorf("accepted a notebook at %s", target)
		}
		repo = t.TempDir()
		write(repo, File, "runtime='python'\n[app]\nentrypoint='app.py'")
		link(repo, "app.py", target)
		if _, err := Load(repo, c); err == nil {
			t.Errorf("accepted an app at %s", target)
		}
	}
	// links within the repository are fine
	repo = t.TempDir()
	write(repo, "real.toml", "runtime='python'\n[[docs]]\npath='nb.py'")
	write(repo, "real.py", "app = marimo.App()")
	link(repo, File, "real.toml")
	link(repo, "nb.py", "real.py")
	if _, err := Load(repo, c); err != nil {
		t.Error(err)
	}
}

func merge(m map[string]string, k, v string) map[string]string {
	out := map[string]string{k: v}
	for k, v := range m {
		out[k] = v
	}
	return out
}
