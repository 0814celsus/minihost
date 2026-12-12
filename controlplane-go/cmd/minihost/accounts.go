package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"golang.org/x/term"

	"minihost/internal/auth"
	"minihost/internal/crypt"
	"minihost/internal/sharing"
	"minihost/internal/store"
)

// askPassword returns the hash of PLATFORM_NEW_PASSWORD or of what is typed in.
func askPassword() (string, error) {
	password := os.Getenv("PLATFORM_NEW_PASSWORD")
	if password == "" {
		ask := func(prompt string) (string, error) {
			fmt.Fprint(os.Stderr, prompt)
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			return string(b), err
		}
		var err error
		if password, err = ask("Password: "); err != nil {
			return "", fmt.Errorf("can't prompt for a password (no terminal? Set PLATFORM_NEW_PASSWORD): %w", err)
		}
		again, err := ask("Repeat: ")
		if err != nil {
			return "", err
		}
		if again != password {
			return "", errors.New("the passwords don't match")
		}
	}
	return crypt.HashPassword(password)
}

func createUser(db *store.DB, out io.Writer, name string, admin bool) error {
	if name = strings.TrimSpace(name); name == "" || utf8.RuneCountInString(name) > 64 {
		return errors.New("a username has 1 to 64 characters")
	}
	if u, err := store.UserByName(db, name); err != nil {
		return err
	} else if u != nil {
		return fmt.Errorf("user %s already exists", name)
	}
	hash, err := askPassword()
	if err != nil {
		return err
	}
	u := &store.User{Username: name, PasswordHash: store.Text(hash), IsAdmin: admin}
	err = db.Tx(func(tx *sqlx.Tx) error {
		if err := store.InsertUser(tx, u); err != nil {
			return err
		}
		return sharing.ClaimInvites(tx, u, false)
	})
	if err != nil {
		return err
	}
	role := "user"
	if admin {
		role = "admin"
	}
	_, err = fmt.Fprintf(out, "Created %s %s.\n", role, name)
	return err
}

func setPassword(db *store.DB, out io.Writer, name string) error {
	u, err := store.UserByName(db, name)
	if err != nil {
		return err
	}
	if u == nil {
		return fmt.Errorf("no user %s", name)
	}
	if u.IsExternal() {
		return fmt.Errorf("%s logs in with single sign-on; set the password in Keycloak", name)
	}
	hash, err := askPassword()
	if err != nil {
		return err
	}
	u.PasswordHash = store.Text(hash)
	u.SessionVersion++
	if err := store.UpdateUser(db, u); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Password for %s changed.\n", name)
	return err
}

func createToken(db *store.DB, out io.Writer, username, name string, days int) error {
	u, err := store.UserByName(db, username)
	if err != nil {
		return err
	}
	if !auth.CanCreate(u) {
		return fmt.Errorf("no admin or publisher called %s", username)
	}
	plain, err := auth.CreateToken(db, u.ID, name, days)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, plain)
	return err
}
