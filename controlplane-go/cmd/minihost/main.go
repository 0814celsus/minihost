// Command minihost is the control plane of a small hosting platform for Shiny
// apps, reports and scheduled jobs.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	_ "time/tzdata" // schedules work without the system's timezone files

	"minihost/internal/config"
	"minihost/internal/store"
)

const usage = `Usage: minihost <command>

  serve [--listen :8000]                    run the control plane
  create-user <username> [--admin]          prompts for a password
  set-password <username>                   also ends the user's sessions
  create-token <username> <name> [--days N] prints an API token once; 0 = no expiry, default 90
  backup [<dir>]                            database, data/ and sites/ as a .tar.gz
  healthcheck                               exit code 0 if the server answers

Configuration comes from PLATFORM_* environment variables. With
PLATFORM_NEW_PASSWORD set, nothing is prompted for.
`

// usageError is a wrong command line.
type usageError string

func (e usageError) Error() string { return string(e) }

func main() {
	err := run(os.Args[1:], os.Stdout)
	var wrong usageError
	switch {
	case errors.As(err, &wrong):
		fmt.Fprintf(os.Stderr, "minihost: %v\n\n%s", err, usage)
		os.Exit(2)
	case err != nil:
		fmt.Fprintln(os.Stderr, "minihost:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return usageError("no command")
	}
	name, args := args[0], args[1:]
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	switch name {
	case "serve":
		listen := fs.String("listen", ":8000", "")
		if _, err := parse(fs, args, 0, 0); err != nil {
			return err
		}
		return serve(*listen)
	case "healthcheck":
		if _, err := parse(fs, args, 0, 0); err != nil {
			return err
		}
		return healthcheck("http://127.0.0.1:8000")
	case "create-user":
		admin := fs.Bool("admin", false, "")
		words, err := parse(fs, args, 1, 1)
		if err != nil {
			return err
		}
		return withDB(func(_ *config.Config, db *store.DB) error { return createUser(db, out, words[0], *admin) })
	case "set-password":
		words, err := parse(fs, args, 1, 1)
		if err != nil {
			return err
		}
		return withDB(func(_ *config.Config, db *store.DB) error { return setPassword(db, out, words[0]) })
	case "create-token":
		days := fs.Int("days", 90, "")
		words, err := parse(fs, args, 2, 2)
		if err != nil {
			return err
		}
		if *days < 0 {
			return usageError("--days can't be negative")
		}
		return withDB(func(_ *config.Config, db *store.DB) error { return createToken(db, out, words[0], words[1], *days) })
	case "backup":
		words, err := parse(fs, args, 0, 1)
		if err != nil {
			return err
		}
		return withDB(func(cfg *config.Config, db *store.DB) error {
			dir := cfg.BackupsDir()
			if len(words) == 1 {
				dir = words[0]
			}
			return backup(cfg, db, out, dir)
		})
	case "help", "-h", "--help":
		_, err := io.WriteString(out, usage)
		return err
	}
	return usageError("unknown command " + name)
}

// parse returns the arguments that aren't flags. Flags may come after them.
func parse(fs *flag.FlagSet, args []string, atLeast, atMost int) (words []string, err error) {
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usageError(err.Error())
		}
		if args = fs.Args(); len(args) == 0 {
			break
		}
		words, args = append(words, args[0]), args[1:]
	}
	if len(words) < atLeast || len(words) > atMost {
		return nil, usageError(fs.Name() + ": wrong number of arguments")
	}
	return words, nil
}

func withDB(fn func(cfg *config.Config, db *store.DB) error) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.EnsureDirs(); err != nil {
		return err
	}
	db, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	return errors.Join(fn(cfg, db), db.Close())
}
