package store

import (
	"encoding/json"
	"slices"

	"minihost/internal/manifest"
	"minihost/internal/schedule"
)

// Where an account comes from (User.AuthSource).
const (
	AuthLocal  = "local"
	AuthOIDC   = "oidc"
	AuthExtern = "extern" // logged in on the public site, see package site
)

type User struct {
	ID       int64  `db:"id"`
	Username string `db:"username"`
	// PasswordHash is empty for users that log in through the OIDC provider.
	PasswordHash Text `db:"password_hash"`
	IsAdmin      bool `db:"is_admin"`
	// IsPublisher users may create projects and deploy the ones they own or co-own.
	IsPublisher bool   `db:"is_publisher"`
	AuthSource  string `db:"auth_source"`
	// ExternalID is the OIDC "sub"; "<issuer>#<sub>" for extern users, so the two
	// realms never mix.
	ExternalID  Text `db:"external_id"`
	Email       Text `db:"email"`
	LastLoginAt Time `db:"last_login_at"`
	// SessionVersion is bumped on a password change, which ends existing sessions.
	SessionVersion int64 `db:"session_version"`
	CreatedAt      Time  `db:"created_at"`
}

// IsExternal reports whether an OIDC provider manages the account.
func (u *User) IsExternal() bool { return u.AuthSource != AuthLocal }

// IsExtern reports whether this is someone from the public site.
func (u *User) IsExtern() bool { return u.AuthSource == AuthExtern }

// Project visibility.
const (
	VisibleToAll = "all_users"  // every logged-in user
	Restricted   = "restricted" // admins + explicit grants
)

type Project struct {
	ID          int64  `db:"id"`
	Name        string `db:"name"`
	Description string `db:"description"`
	GitURL      string `db:"git_url"`
	Branch      string `db:"branch"`
	GitUsername Text   `db:"git_username"`
	GitTokenEnc Text   `db:"git_token_enc"`
	SSHKeyEnc   Text   `db:"ssh_key_enc"`
	Visibility  string `db:"visibility"`
	// Internet makes the project reachable on the public site (admins only).
	// Without it, people from the internet can neither be invited nor open the
	// project, even with a share.
	Internet            bool   `db:"internet"`
	WebhookSecret       string `db:"webhook_secret"`
	PollInterval        ID     `db:"poll_interval_minutes"`
	LastPolledAt        Time   `db:"last_polled_at"`
	CurrentDeploymentID ID     `db:"current_deployment_id"`
	OwnerID             ID     `db:"owner_id"`
	CreatedAt           Time   `db:"created_at"`
}

// Project roles, stored in ProjectAccess and ProjectInvite.
const (
	RoleViewer  = "viewer"
	RoleCoowner = "coowner"
)

// Grant is a project shared with a user, joined with who that is.
type Grant struct {
	UserID     int64  `db:"user_id"`
	ProjectID  int64  `db:"project_id"`
	Role       string `db:"role"`
	Username   string `db:"username"`
	Email      Text   `db:"email"`
	AuthSource string `db:"auth_source"`
}

// Invite is sharing with someone who hasn't logged in yet; it becomes a grant at
// their first login (matched on username or e-mail). Invites for people from the
// internet (audience "extern") are only claimed by extern users with a verified
// e-mail address, internal ones only by everyone else.
type Invite struct {
	ID          int64  `db:"id"`
	ProjectID   int64  `db:"project_id"`
	Username    string `db:"username"` // lower-case username or e-mail
	Role        string `db:"role"`
	Audience    string `db:"audience"` // internal | extern
	InvitedByID ID     `db:"invited_by_id"`
	CreatedAt   Time   `db:"created_at"`
}

// Status of deployments and runs.
const (
	Pending   = "pending"
	Building  = "building"
	Rendering = "rendering"
	Queued    = "queued"
	Running   = "running"
	Success   = "success"
	Failed    = "failed"
	TimedOut  = "timed_out"
)

type Deployment struct {
	ID            int64  `db:"id"`
	ProjectID     int64  `db:"project_id"`
	Status        string `db:"status"` // pending | building | rendering | success | failed
	Trigger       string `db:"trigger"`
	CommitSHA     Text   `db:"commit_sha"`
	CommitMessage Text   `db:"commit_message"`
	ImageTag      Text   `db:"image_tag"`
	ManifestJSON  Text   `db:"manifest_json"`
	Error         Text   `db:"error"`
	LogPath       string `db:"log_path"`
	CreatedAt     Time   `db:"created_at"`
	FinishedAt    Time   `db:"finished_at"`
}

func (d *Deployment) Finished() bool { return d.Status == Success || d.Status == Failed }

// ShortSHA is the abbreviated commit.
func (d *Deployment) ShortSHA() string { return short(string(d.CommitSHA)) }

func short(sha string) string { return sha[:min(len(sha), 12)] }

// Manifest is the validated platform.toml this deployment was built with, nil if
// there is none (yet).
func (d *Deployment) Manifest() *manifest.Manifest {
	if d == nil || d.ManifestJSON == "" {
		return nil
	}
	var m manifest.Manifest
	if err := json.Unmarshal([]byte(d.ManifestJSON), &m); err != nil {
		return nil
	}
	return &m
}

// States of an app.
const (
	AppStopped  = "stopped"
	AppStarting = "starting"
	AppRunning  = "running"
	AppFailed   = "failed"
)

type App struct {
	ProjectID    int64  `db:"project_id"`
	State        string `db:"state"`
	ContainerID  Text   `db:"container_id"`
	StartedAt    Time   `db:"started_at"`
	LastActivity Time   `db:"last_activity"`
	Error        Text   `db:"error"`
}

// Kinds of jobs.
const (
	KindCommand = "command" // a [[jobs]] entry from platform.toml
	KindReport  = "report"  // renders one [[docs]] entry
)

// Job is something that can be run or scheduled. Either kind can get a calendar
// schedule in the UI (ScheduleSpec); for a command job it overrides the cron line
// from platform.toml (Schedule).
type Job struct {
	ID              int64  `db:"id"`
	ProjectID       int64  `db:"project_id"`
	Name            string `db:"name"`
	Kind            string `db:"kind"`
	DocPath         Text   `db:"doc_path"`
	ScheduleSpec    Text   `db:"schedule_spec"`
	CommandJSON     string `db:"command_json"`
	Schedule        Text   `db:"schedule"`
	TimeoutSeconds  int    `db:"timeout_seconds"`
	Memory          string `db:"memory"`
	RenderDocsAfter bool   `db:"render_docs_after"`
	Enabled         bool   `db:"enabled"`
}

func (j *Job) IsReport() bool { return j.Kind == KindReport }

// Label is what the UI calls the job.
func (j *Job) Label() string {
	if j.IsReport() {
		return string(j.DocPath)
	}
	return j.Name
}

// Section is the part of the project page the job is shown in.
func (j *Job) Section() string {
	if j.IsReport() {
		return "reports"
	}
	return "jobs"
}

func (j *Job) Command() []string {
	var cmd []string
	_ = json.Unmarshal([]byte(j.CommandJSON), &cmd) // only ever written by SetCommand
	return cmd
}

func (j *Job) SetCommand(cmd []string) {
	if cmd == nil {
		cmd = []string{}
	}
	b, _ := json.Marshal(cmd)
	j.CommandJSON = string(b)
}

// Spec is the calendar schedule set in the UI, nil if there is none.
func (j *Job) Spec() *schedule.Spec {
	if j.ScheduleSpec == "" {
		return nil
	}
	s, err := schedule.FromJSON(string(j.ScheduleSpec))
	if err != nil {
		return nil
	}
	return s
}

// HasSchedule reports whether the job runs on its own (unless it is paused).
func (j *Job) HasSchedule() bool {
	return j.ScheduleSpec != "" || (!j.IsReport() && j.Schedule != "")
}

type Run struct {
	ID          int64  `db:"id"`
	JobID       int64  `db:"job_id"`
	Trigger     string `db:"trigger"` // schedule | manual | api
	Status      string `db:"status"`  // queued | running | success | failed | timed_out
	ExitCode    *int   `db:"exit_code"`
	ContainerID Text   `db:"container_id"`
	Error       Text   `db:"error"`
	LogPath     string `db:"log_path"`
	CreatedAt   Time   `db:"created_at"`
	StartedAt   Time   `db:"started_at"`
	FinishedAt  Time   `db:"finished_at"`
}

func (r *Run) Finished() bool {
	return slices.Contains([]string{Success, Failed, TimedOut}, r.Status)
}

type Secret struct {
	ID        int64  `db:"id"`
	ProjectID int64  `db:"project_id"`
	Key       string `db:"key"`
	ValueEnc  string `db:"value_enc"`
}

// OIDCToken holds the provider's access and refresh token of one single sign-on
// session, kept for apps that receive the viewer's access token. The session
// cookie holds the random id. Both tokens are encrypted; the row is deleted at
// logout and purged once the session has expired.
type OIDCToken struct {
	ID             string `db:"id"`
	UserID         int64  `db:"user_id"`
	Site           string `db:"site"` // which provider issued it
	AccessTokenEnc string `db:"access_token_enc"`
	// RefreshTokenEnc is empty when the provider sent none, or refused it (its
	// session is over).
	RefreshTokenEnc  Text `db:"refresh_token_enc"`
	ExpiresAt        Time `db:"expires_at"` // of the access token
	SessionExpiresAt Time `db:"session_expires_at"`
	CreatedAt        Time `db:"created_at"`
}

// APIToken is a personal API token. Only its SHA-256 hash is stored; the token
// itself is shown once.
type APIToken struct {
	ID         int64  `db:"id"`
	UserID     int64  `db:"user_id"`
	Name       string `db:"name"`
	TokenHash  string `db:"token_hash"`
	Prefix     string `db:"prefix"`
	CreatedAt  Time   `db:"created_at"`
	ExpiresAt  Time   `db:"expires_at"`
	LastUsedAt Time   `db:"last_used_at"`
}
