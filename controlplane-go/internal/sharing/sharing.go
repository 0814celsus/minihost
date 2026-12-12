// Package sharing shares projects with other users (viewer or co-owner),
// including people who haven't logged in yet: those are stored as invites and
// claimed at their first login.
//
// People from the public site (AuthSource "extern", see package site) are a
// separate audience: they are addressed as "extern:<e-mail>", can only be
// viewers, only of projects switched on for the internet, and only claim invites
// with a verified e-mail address. An internal account with the same e-mail
// address is a different person as far as sharing is concerned.
package sharing

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"minihost/internal/store"
)

const (
	internalAudience = "internal"
	externPrefix     = store.AuthExtern + ":"
)

// Results of Share.
const (
	Granted = "granted"
	Invited = "invited"
)

// Error is a message for the person who shares.
type Error string

func (e Error) Error() string { return string(e) }

// parseWho splits "extern:Ann@x.org" into true, "Ann@x.org" and "bob" into false, "bob".
func parseWho(who string) (extern bool, name string) {
	who = strings.TrimSpace(who)
	if len(who) >= len(externPrefix) && strings.EqualFold(who[:len(externPrefix)], externPrefix) {
		return true, strings.TrimSpace(who[len(externPrefix):])
	}
	return false, who
}

// Address is how to refer to someone in forms and the API.
func Address(extern bool, name string) string {
	if extern {
		return externPrefix + name
	}
	return name
}

func audience(extern bool) string {
	if extern {
		return store.AuthExtern
	}
	return internalAudience
}

// Share gives someone (a username or e-mail address, "extern:<e-mail>" for people
// from the internet) a role. It returns Granted or Invited.
func Share(q store.Q, p *store.Project, who, role string, by *store.User) (string, error) {
	extern, name := parseWho(who)
	if role != store.RoleViewer && role != store.RoleCoowner {
		return "", Error("Choose viewer or co-owner.")
	}
	if name == "" || utf8.RuneCountInString(name) > 255 {
		return "", Error("Enter a username or e-mail address.")
	}
	if extern {
		switch {
		case !p.Internet:
			return "", Error("People from the internet can only be added to projects that an admin has made reachable from the internet.")
		case role != store.RoleViewer:
			return "", Error("People from the internet can only be viewers.")
		case !strings.Contains(name, "@"):
			return "", Error("People from the internet are added by e-mail address.")
		}
	}
	u, err := store.UserByNameOrEmail(q, name, extern)
	if err != nil {
		return "", err
	}
	if u == nil {
		inv := store.Invite{ProjectID: p.ID, Username: strings.ToLower(name), Role: role, Audience: audience(extern)}
		if by != nil {
			inv.InvitedByID = store.ID(by.ID)
		}
		return Invited, store.SetInvite(q, inv)
	}
	if u.ID == int64(p.OwnerID) {
		return "", Error(u.Username + " owns this project already.")
	}
	return Granted, store.SetGrant(q, u.ID, p.ID, role)
}

// Unshare removes a grant or a pending invite. It reports whether there was one.
func Unshare(q store.Q, p *store.Project, who string) (removed bool, err error) {
	extern, name := parseWho(who)
	u, err := store.UserByNameOrEmail(q, name, extern)
	if err != nil {
		return false, err
	}
	if u != nil {
		if removed, err = store.DeleteGrant(q, u.ID, p.ID); err != nil {
			return false, err
		}
	}
	invites, err := store.InvitesFor(q, []string{strings.ToLower(name)}, audience(extern))
	if err != nil {
		return false, err
	}
	for _, inv := range invites {
		if inv.ProjectID != p.ID {
			continue
		}
		if err := store.DeleteInvite(q, inv.ID); err != nil {
			return false, err
		}
		removed = true
	}
	return removed, nil
}

// ClaimInvites turns the invites for this user's username and e-mail address into
// grants, when the account is created and at every login.
//
// Extern users only claim extern invites, and only with a verified e-mail;
// everyone else only claims internal invites.
func ClaimInvites(q store.Q, u *store.User, emailVerified bool) error {
	names := []string{strings.ToLower(u.Username)}
	if u.Email != "" {
		names = append(names, strings.ToLower(string(u.Email)))
	}
	if u.IsExtern() && (!emailVerified || u.Email == "") {
		return nil
	}
	invites, err := store.InvitesFor(q, names, audience(u.IsExtern()))
	if err != nil {
		return err
	}
	for _, inv := range invites {
		if err := claim(q, u, inv); err != nil {
			return fmt.Errorf("claiming an invite: %w", err)
		}
	}
	return nil
}

func claim(q store.Q, u *store.User, inv store.Invite) error {
	p, err := store.ProjectByID(q, inv.ProjectID)
	if err != nil {
		return err
	}
	if p != nil && int64(p.OwnerID) != u.ID {
		role := inv.Role
		if u.IsExtern() {
			role = store.RoleViewer
		}
		has, err := store.GrantRole(q, u.ID, p.ID)
		if err != nil {
			return err
		}
		if has == "" || role == store.RoleCoowner { // never take rights away
			if err := store.SetGrant(q, u.ID, p.ID, role); err != nil {
				return err
			}
		}
	}
	return store.DeleteInvite(q, inv.ID)
}

// Member is one line of a project's sharing list. Who is what to send back to
// change or remove it.
type Member struct {
	Username string     `json:"username"`
	Email    store.Text `json:"email"`
	Role     string     `json:"role"` // owner | coowner | viewer
	Pending  bool       `json:"pending"`
	UserID   store.ID   `json:"user_id"`
	Extern   bool       `json:"extern"`
	Who      string     `json:"who"`
}

// Members lists the owner, the grants and the invites of a project.
func Members(q store.Q, p *store.Project) ([]Member, error) {
	out := []Member{}
	if p.OwnerID != 0 {
		owner, err := store.UserByID(q, int64(p.OwnerID))
		if err != nil {
			return nil, err
		}
		if owner != nil {
			out = append(out, Member{Username: owner.Username, Email: owner.Email, Role: "owner", UserID: p.OwnerID, Who: owner.Username})
		}
	}
	grants, err := store.Grants(q, p.ID)
	if err != nil {
		return nil, err
	}
	for _, g := range grants {
		extern := g.AuthSource == store.AuthExtern
		out = append(out, Member{Username: g.Username, Email: g.Email, Role: g.Role, UserID: store.ID(g.UserID), Extern: extern,
			Who: Address(extern, g.Username)})
	}
	invites, err := store.Invites(q, p.ID)
	if err != nil {
		return nil, err
	}
	for _, inv := range invites {
		extern := inv.Audience == store.AuthExtern
		out = append(out, Member{Username: inv.Username, Role: inv.Role, Pending: true, Extern: extern, Who: Address(extern, inv.Username)})
	}
	return out, nil
}

// Contains reports whether someone with this address is in the list already.
func Contains(members []Member, who string) bool {
	return slices.ContainsFunc(members, func(m Member) bool { return strings.EqualFold(m.Who, who) })
}
