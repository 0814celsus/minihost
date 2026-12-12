package web

import (
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"

	"minihost/internal/auth"
	"minihost/internal/crypt"
	"minihost/internal/sharing"
	"minihost/internal/store"
)

// Managing user accounts, for admins.
func (s *Server) userRoutes() {
	s.handle("GET /users", admin, func(q *req) error { return q.usersPage(200, "") })
	s.handle("POST /users", admin, createUser)
	s.handle("POST /users/{id}/password", admin, resetPassword)
	s.handle("POST /users/{id}/admin", admin, toggleAdmin)
	s.handle("POST /users/{id}/publisher", admin, togglePublisher)
	s.handle("POST /users/{id}/delete", admin, deleteUser)
}

type usersPage struct {
	page
	Users         []store.User
	Grants        map[int64]string // by user
	Error         string
	SSO           bool
	AdminRole     string
	PublisherRole string
	LocalLogin    string
}

func (q *req) usersPage(status int, errText string) error {
	cfg := q.s.Cfg
	p := usersPage{page: q.page(), Grants: map[int64]string{}, Error: errText, SSO: cfg.OIDCEnabled(), AdminRole: cfg.OIDCAdminRole,
		PublisherRole: cfg.OIDCPublisherRole, LocalLogin: cfg.LocalLogin}
	var err error
	if p.Users, err = store.Users(q.s.DB); err != nil {
		return err
	}
	granted, err := store.GrantedProjects(q.s.DB)
	if err != nil {
		return err
	}
	labels := map[string]string{store.RoleCoowner: " (co-owner)", auth.RoleOwner: " (owner)"}
	for _, g := range granted {
		if p.Grants[g.UserID] != "" {
			p.Grants[g.UserID] += ", "
		}
		p.Grants[g.UserID] += g.Project + labels[g.Role]
	}
	return q.render(status, "users.html", p)
}

func createUser(q *req) error {
	if err := q.required("username", "password"); err != nil {
		return err
	}
	name := strings.TrimSpace(q.form("username"))
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return q.usersPage(400, "Username must be 1–64 characters.")
	}
	hash, err := crypt.HashPassword(q.form("password"))
	if err != nil {
		return q.usersPage(400, err.Error())
	}
	exists := false
	err = q.s.DB.Tx(func(tx *sqlx.Tx) error {
		old, err := store.UserByName(tx, name)
		if exists = old != nil; exists || err != nil {
			return err
		}
		u := &store.User{Username: name, PasswordHash: store.Text(hash), IsAdmin: truthy(q.form("is_admin")), IsPublisher: truthy(q.form("is_publisher"))}
		if err := store.InsertUser(tx, u); err != nil {
			return err
		}
		return sharing.ClaimInvites(tx, u, false)
	})
	if err != nil {
		return err
	}
	if exists {
		return q.usersPage(400, "User "+name+" already exists.")
	}
	return q.redirect("/users")
}

// changeUser loads the user in the path and runs change in a transaction. change
// returns why it refuses, or "".
func (q *req) changeUser(change func(tx *sqlx.Tx, u *store.User) (refusal string, err error)) error {
	refusal := ""
	err := q.s.DB.Tx(func(tx *sqlx.Tx) error {
		u, err := store.UserByID(tx, q.id())
		if err != nil {
			return err
		}
		if u == nil {
			return fail(404, "No such user")
		}
		refusal, err = change(tx, u)
		return err
	})
	if err != nil {
		return err
	}
	if refusal != "" {
		return q.usersPage(400, refusal)
	}
	return q.redirect("/users")
}

func lastAdmin(tx *sqlx.Tx, u *store.User) (bool, error) {
	if !u.IsAdmin {
		return false, nil
	}
	n, err := store.AdminCount(tx)
	return n == 1, err
}

func resetPassword(q *req) error {
	if err := q.required("password"); err != nil {
		return err
	}
	return q.changeUser(func(tx *sqlx.Tx, u *store.User) (string, error) {
		if u.IsExternal() {
			return u.Username + " logs in with single sign-on; set the password in Keycloak.", nil
		}
		err := setPassword(tx, u, q.form("password"))
		if errors.Is(err, crypt.ErrPasswordTooShort) {
			return err.Error(), nil
		}
		return "", err
	})
}

func toggleAdmin(q *req) error {
	return q.changeUser(func(tx *sqlx.Tx, u *store.User) (string, error) {
		if u.IsExternal() {
			return "Keycloak decides whether " + u.Username + " is an admin.", nil
		}
		if last, err := lastAdmin(tx, u); last || err != nil {
			return "You can't remove the last admin.", err
		}
		u.IsAdmin = !u.IsAdmin
		return "", store.UpdateUser(tx, u)
	})
}

func togglePublisher(q *req) error {
	return q.changeUser(func(tx *sqlx.Tx, u *store.User) (string, error) {
		if u.IsExternal() {
			return "Keycloak decides whether " + u.Username + " is a publisher.", nil
		}
		u.IsPublisher = !u.IsPublisher
		return "", store.UpdateUser(tx, u)
	})
}

func deleteUser(q *req) error {
	return q.changeUser(func(tx *sqlx.Tx, u *store.User) (string, error) {
		if last, err := lastAdmin(tx, u); last || err != nil {
			return "You can't delete the last admin.", err
		}
		return "", store.DeleteUser(tx, u.ID)
	})
}
