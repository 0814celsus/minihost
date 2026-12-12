package core

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	keepAppLogs = 20
	tailBytes   = 200_000
)

func (c *Core) logFile(kind string, id int64) string {
	dir := filepath.Join(c.Cfg.LogsDir(), kind)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		slog.Error("creating a log directory", "error", err)
	}
	return filepath.Join(dir, strconv.FormatInt(id, 10)+".log")
}

func (c *Core) DeploymentLog(id int64) string { return c.logFile("deployments", id) }
func (c *Core) RunLog(id int64) string        { return c.logFile("runs", id) }

// RemoveLog deletes a log file; it's fine if there is none.
func RemoveLog(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("removing a log file", "error", err)
	}
}

// OpenLog opens a log file for appending.
func OpenLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
}

// Logf appends a "[miniHost]" line to a deployment or run log.
func Logf(path, format string, args ...any) {
	f, err := OpenLog(path)
	if err == nil {
		_, err = fmt.Fprintf(f, "[miniHost] "+strings.TrimSuffix(format, "\n")+"\n", args...)
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		slog.Error("writing a log file", "error", err)
	}
}

// Tail returns the end of a log file, "" if it doesn't exist.
func Tail(path string) string { return TailN(path, tailBytes) }

// TailN is Tail for at most maxBytes bytes.
func TailN(path string, maxBytes int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	prefix := ""
	if info, err := f.Stat(); err == nil && info.Size() > maxBytes {
		prefix = "…(truncated)…\n"
		_, _ = f.Seek(-maxBytes, io.SeekEnd)
	}
	data, _ := io.ReadAll(io.LimitReader(f, maxBytes))
	return prefix + strings.ToValidUTF8(string(data), "�")
}

// ReadFrom reads up to limit bytes of a log from an offset on.
func ReadFrom(path string, offset, limit int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, _ := io.ReadAll(io.NewSectionReader(f, offset, limit))
	return data
}

func (c *Core) appLogDir(project string) string {
	return filepath.Join(c.Cfg.LogsDir(), "apps", project)
}

// SaveAppLog keeps the output of an app container that is about to be removed.
func (c *Core) SaveAppLog(project string, data []byte) error {
	dir := c.appLogDir(project)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	name := time.Now().In(c.Cfg.Location()).Format("20060102-150405") + ".log"
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		return err
	}
	for i, old := range c.appLogs(project) {
		if i >= keepAppLogs {
			RemoveLog(old)
		}
	}
	return nil
}

// appLogs lists a project's saved app logs, newest first.
func (c *Core) appLogs(project string) []string {
	files, _ := filepath.Glob(filepath.Join(c.appLogDir(project), "*.log"))
	slices.Sort(files)
	slices.Reverse(files)
	return files
}

// LastAppLog returns the newest saved app log, "" if there is none.
func (c *Core) LastAppLog(project string) string {
	if files := c.appLogs(project); len(files) > 0 {
		return files[0]
	}
	return ""
}
