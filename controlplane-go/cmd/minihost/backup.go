package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"minihost/internal/config"
	"minihost/internal/store"
)

// backup writes platform-<time>.tar.gz with a consistent copy of the database
// (platform.sqlite), data/ and sites/ to dir, and prints its path.
func backup(cfg *config.Config, db *store.DB, out io.Writer, dir string) (err error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	base := filepath.Join(dir, "platform-"+time.Now().In(cfg.Location()).Format("20060102-150405"))
	snapshot, partial, archive := base+".sqlite", base+".tar.gz.partial", base+".tar.gz"
	defer os.Remove(snapshot)
	if err := db.Snapshot(snapshot); err != nil {
		return fmt.Errorf("copying the database: %w", err)
	}
	f, err := os.Create(partial)
	if err != nil {
		return err
	}
	defer os.Remove(partial)
	zip := gzip.NewWriter(f)
	t := tar.NewWriter(zip)
	err = addTree(t, snapshot, "platform.sqlite")
	for _, sub := range []string{"data", "sites"} {
		if err == nil {
			err = addTree(t, filepath.Join(cfg.Root, sub), sub)
		}
	}
	if err = errors.Join(err, t.Close(), zip.Close(), f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(partial, archive); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, archive)
	return err
}

// addTree adds a file or directory to the archive as name. Files that vanish
// while projects are working are left out.
func addTree(t *tar.Writer, root, name string) error {
	return filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err == nil {
			var rel string
			if rel, err = filepath.Rel(root, path); err == nil {
				err = addFile(t, path, filepath.Join(name, rel))
			}
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
}

func addFile(t *tar.Writer, path, name string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	link := ""
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		if link, err = os.Readlink(path); err != nil {
			return err
		}
	case !info.IsDir() && !info.Mode().IsRegular():
		slog.Warn("not in the backup: neither a file nor a directory", "path", path)
		return nil
	}
	h, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	h.Name = filepath.ToSlash(name)
	if info.IsDir() {
		h.Name += "/"
	}
	if !info.Mode().IsRegular() {
		return t.WriteHeader(h)
	}
	// Before the header, in case it is gone. Projects can change their data while
	// we are at it: don't follow a link, or wait for a pipe, that replaced the file.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return fs.ErrNotExist
	} else if err != nil {
		return err
	}
	defer f.Close()
	if err := t.WriteHeader(h); err != nil {
		return err
	}
	// The file may grow or shrink meanwhile; the archive needs the size in the header.
	n, err := io.Copy(t, io.LimitReader(f, h.Size))
	if err == nil && n < h.Size {
		slog.Warn("a file shrank during the backup; padded with zeros", "path", path)
		_, err = io.CopyN(t, zeros{}, h.Size-n)
	}
	return err
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) {
	clear(b)
	return len(b), nil
}
