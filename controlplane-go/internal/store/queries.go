package store

import (
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// Functions that load one row return nil without an error if it doesn't exist.

const (
	activeDeployment = "status IN ('pending', 'building', 'rendering')"
	activeRun        = "status IN ('queued', 'running')"
)

// ---- users -----------------------------------------------------------------------

func UserByID(q Q, id int64) (*User, error) {
	return one[User](q, "SELECT * FROM users WHERE id = ?", id)
}

func UserByName(q Q, username string) (*User, error) {
	return one[User](q, "SELECT * FROM users WHERE username = ?", username)
}

func UserByExternalID(q Q, id string) (*User, error) {
	return one[User](q, "SELECT * FROM users WHERE external_id = ?", id)
}

func Users(q Q) ([]User, error) { return all[User](q, "SELECT * FROM users ORDER BY username") }

func audience(extern bool) string {
	if extern {
		return "auth_source = 'extern'"
	}
	return "auth_source <> 'extern'"
}

// UserByNameOrEmail finds someone to share with. People from the internet and
// everyone else are separate audiences.
func UserByNameOrEmail(q Q, name string, extern bool) (*User, error) {
	name = strings.ToLower(name)
	return one[User](q, "SELECT * FROM users WHERE "+audience(extern)+
		" AND (lower(username) = ? OR lower(email) = ?) ORDER BY id LIMIT 1", name, name)
}

// SearchUsers finds accounts whose username or e-mail contains text.
func SearchUsers(q Q, text string, limit int) ([]User, error) {
	like := "%" + strings.ToLower(text) + "%"
	return all[User](q, "SELECT * FROM users WHERE lower(username) LIKE ? OR lower(email) LIKE ? LIMIT ?", like, like, limit)
}

// InsertUser fills in the id, session version and creation time.
func InsertUser(q Q, u *User) (err error) {
	if u.AuthSource == "" {
		u.AuthSource = AuthLocal
	}
	u.SessionVersion, u.CreatedAt = 1, Now()
	u.ID, err = insert(q, `INSERT INTO users (username, password_hash, is_admin, is_publisher, auth_source, external_id,
		email, last_login_at, session_version, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.Username, u.PasswordHash, u.IsAdmin, u.IsPublisher, u.AuthSource, u.ExternalID, u.Email, u.LastLoginAt,
		u.SessionVersion, u.CreatedAt)
	return err
}

// UpdateUser saves everything an admin, a login or the user can change.
func UpdateUser(q Q, u *User) error {
	return exec(q, `UPDATE users SET username = ?, password_hash = ?, is_admin = ?, is_publisher = ?, email = ?,
		last_login_at = ?, session_version = ? WHERE id = ?`,
		u.Username, u.PasswordHash, u.IsAdmin, u.IsPublisher, u.Email, u.LastLoginAt, u.SessionVersion, u.ID)
}

func DeleteUser(q Q, id int64) error { return exec(q, "DELETE FROM users WHERE id = ?", id) }

func AdminCount(q Q) (n int, err error) {
	err = q.Get(&n, "SELECT count(*) FROM users WHERE is_admin")
	return n, err
}

// ---- projects ----------------------------------------------------------------------

func ProjectByID(q Q, id int64) (*Project, error) {
	return one[Project](q, "SELECT * FROM projects WHERE id = ?", id)
}

func ProjectByName(q Q, name string) (*Project, error) {
	return one[Project](q, "SELECT * FROM projects WHERE name = ?", name)
}

func Projects(q Q) ([]Project, error) {
	return all[Project](q, "SELECT * FROM projects ORDER BY name")
}

// InsertProject fills in the id and creation time.
func InsertProject(q Q, p *Project) (err error) {
	p.CreatedAt = Now()
	p.ID, err = insert(q, `INSERT INTO projects (name, description, git_url, branch, git_username, git_token_enc,
		ssh_key_enc, visibility, internet, webhook_secret, poll_interval_minutes, owner_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.Name, p.Description, p.GitURL, p.Branch, p.GitUsername, p.GitTokenEnc, p.SSHKeyEnc, p.Visibility,
		p.Internet, p.WebhookSecret, p.PollInterval, p.OwnerID, p.CreatedAt)
	return err
}

// UpdateProject saves the settings. The live deployment and the time of the last
// poll are changed by the functions below, which can run at the same time.
func UpdateProject(q Q, p *Project) error {
	return exec(q, `UPDATE projects SET description = ?, git_url = ?, branch = ?, git_username = ?, git_token_enc = ?,
		ssh_key_enc = ?, visibility = ?, internet = ?, webhook_secret = ?, poll_interval_minutes = ?, owner_id = ?
		WHERE id = ?`,
		p.Description, p.GitURL, p.Branch, p.GitUsername, p.GitTokenEnc, p.SSHKeyEnc, p.Visibility, p.Internet,
		p.WebhookSecret, p.PollInterval, p.OwnerID, p.ID)
}

func SetCurrentDeployment(q Q, projectID int64, deploymentID ID) error {
	return exec(q, "UPDATE projects SET current_deployment_id = ? WHERE id = ?", deploymentID, projectID)
}

func SetLastPolled(q Q, projectID int64, at Time) error {
	return exec(q, "UPDATE projects SET last_polled_at = ? WHERE id = ?", at, projectID)
}

// DeleteProject removes the project and, by cascade, everything that belongs to it.
func DeleteProject(q Q, id int64) error { return exec(q, "DELETE FROM projects WHERE id = ?", id) }

// ---- sharing -------------------------------------------------------------------------

const grantQuery = `SELECT a.user_id, a.project_id, a.role, u.username, u.email, u.auth_source
	FROM project_access a JOIN users u ON u.id = a.user_id `

// GrantRole is the role a project is shared with a user as, "" if it isn't.
func GrantRole(q Q, userID, projectID int64) (string, error) {
	g, err := one[Grant](q, grantQuery+"WHERE a.user_id = ? AND a.project_id = ?", userID, projectID)
	if g == nil || err != nil {
		return "", err
	}
	return g.Role, nil
}

func Grants(q Q, projectID int64) ([]Grant, error) {
	return all[Grant](q, grantQuery+"WHERE a.project_id = ? ORDER BY lower(u.username)", projectID)
}

func SetGrant(q Q, userID, projectID int64, role string) error {
	return exec(q, `INSERT INTO project_access (user_id, project_id, role) VALUES (?, ?, ?)
		ON CONFLICT (user_id, project_id) DO UPDATE SET role = excluded.role`, userID, projectID, role)
}

// DeleteGrant reports whether there was one.
func DeleteGrant(q Q, userID, projectID int64) (bool, error) {
	res, err := q.Exec("DELETE FROM project_access WHERE user_id = ? AND project_id = ?", userID, projectID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// GrantedProject is one line of the "Project access" column on the users page.
type GrantedProject struct {
	UserID  int64  `db:"user_id"`
	Project string `db:"name"`
	Role    string `db:"role"`
}

// GrantedProjects lists all grants and ownerships (role "owner").
func GrantedProjects(q Q) ([]GrantedProject, error) {
	return all[GrantedProject](q, `SELECT a.user_id, p.name, a.role FROM project_access a JOIN projects p ON p.id = a.project_id
		UNION ALL SELECT owner_id, name, 'owner' FROM projects WHERE owner_id IS NOT NULL`)
}

func Invites(q Q, projectID int64) ([]Invite, error) {
	return all[Invite](q, "SELECT * FROM project_invites WHERE project_id = ? ORDER BY username", projectID)
}

// InvitesFor lists the invites addressed to one of these (lower-case) names.
func InvitesFor(q Q, names []string, audience string) ([]Invite, error) {
	query, args, err := sqlx.In("SELECT * FROM project_invites WHERE username IN (?) AND audience = ?", names, audience)
	if err != nil {
		return nil, err
	}
	return all[Invite](q, query, args...)
}

// SetInvite adds an invite or changes the pending one for the same name.
func SetInvite(q Q, inv Invite) error {
	return exec(q, `INSERT INTO project_invites (project_id, username, role, audience, invited_by_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (project_id, username) DO UPDATE SET role = excluded.role, audience = excluded.audience`,
		inv.ProjectID, inv.Username, inv.Role, inv.Audience, inv.InvitedByID, Now())
}

func DeleteInvite(q Q, id int64) error {
	return exec(q, "DELETE FROM project_invites WHERE id = ?", id)
}

// ---- deployments ------------------------------------------------------------------------

func DeploymentByID(q Q, id int64) (*Deployment, error) {
	return one[Deployment](q, "SELECT * FROM deployments WHERE id = ?", id)
}

// Current is the project's live deployment, nil if it was never deployed.
func Current(q Q, p *Project) (*Deployment, error) {
	if p.CurrentDeploymentID == 0 {
		return nil, nil
	}
	return DeploymentByID(q, int64(p.CurrentDeploymentID))
}

// Deployments lists a project's deployments, newest first. limit < 0 means all.
func Deployments(q Q, projectID int64, limit int) ([]Deployment, error) {
	return all[Deployment](q, "SELECT * FROM deployments WHERE project_id = ? ORDER BY id DESC LIMIT ?", projectID, limit)
}

// ActiveDeployment is the one in progress, nil if there is none.
func ActiveDeployment(q Q, projectID int64) (*Deployment, error) {
	return one[Deployment](q, "SELECT * FROM deployments WHERE project_id = ? AND "+activeDeployment+
		" ORDER BY id DESC LIMIT 1", projectID)
}

// InsertDeployment fills in the id and creation time.
func InsertDeployment(q Q, d *Deployment) (err error) {
	if d.CreatedAt.IsZero() {
		d.CreatedAt = Now()
	}
	d.ID, err = insert(q, `INSERT INTO deployments (project_id, status, "trigger", commit_sha, commit_message, image_tag,
		manifest_json, error, log_path, created_at, finished_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.ProjectID, d.Status, d.Trigger, d.CommitSHA, d.CommitMessage, d.ImageTag, d.ManifestJSON, d.Error, d.LogPath,
		d.CreatedAt, d.FinishedAt)
	return err
}

// UpdateDeployment saves a deployment. Only the worker that runs it calls this.
func UpdateDeployment(q Q, d *Deployment) error {
	return exec(q, `UPDATE deployments SET status = ?, commit_sha = ?, commit_message = ?, image_tag = ?, manifest_json = ?,
		error = ?, log_path = ?, finished_at = ? WHERE id = ?`,
		d.Status, d.CommitSHA, d.CommitMessage, d.ImageTag, d.ManifestJSON, d.Error, d.LogPath, d.FinishedAt, d.ID)
}

// FailActiveDeployments closes deployments that a restart interrupted.
func FailActiveDeployments(q Q, reason string) error {
	return exec(q, "UPDATE deployments SET status = 'failed', error = ?, finished_at = ? WHERE "+activeDeployment, reason, Now())
}

// ---- apps ---------------------------------------------------------------------------------

func AppByProject(q Q, projectID int64) (*App, error) {
	return one[App](q, "SELECT * FROM apps WHERE project_id = ?", projectID)
}

// AddApp adds the app row of a project unless it exists.
func AddApp(q Q, projectID int64) error {
	return exec(q, "INSERT INTO apps (project_id, state) VALUES (?, 'stopped') ON CONFLICT DO NOTHING", projectID)
}

func DeleteApp(q Q, projectID int64) error {
	return exec(q, "DELETE FROM apps WHERE project_id = ?", projectID)
}

// AppState is an app's state together with its project's name.
type AppState struct {
	Project string `db:"name"`
	State   string `db:"state"`
}

func AppStates(q Q) ([]AppState, error) {
	return all[AppState](q, "SELECT p.name, a.state FROM apps a JOIN projects p ON p.id = a.project_id")
}

const whereProject = " WHERE project_id = (SELECT id FROM projects WHERE name = ?)"

// SetAppState changes the state; a container id or error from before is cleared.
func SetAppState(q Q, project, state string, container, errText Text) error {
	return exec(q, "UPDATE apps SET state = ?, container_id = ?, error = ?"+whereProject, state, container, errText, project)
}

func SetAppStarted(q Q, project string, container Text) error {
	now := Now()
	return exec(q, "UPDATE apps SET container_id = ?, started_at = ?, last_activity = ?"+whereProject, container, now, now, project)
}

func SetAppActivity(q Q, project string, at Time) error {
	return exec(q, "UPDATE apps SET last_activity = ?"+whereProject, at, project)
}

// ---- jobs and runs -------------------------------------------------------------------------

func JobByID(q Q, id int64) (*Job, error) {
	return one[Job](q, "SELECT * FROM jobs WHERE id = ?", id)
}

func Jobs(q Q, projectID int64) ([]Job, error) {
	return all[Job](q, "SELECT * FROM jobs WHERE project_id = ? ORDER BY name", projectID)
}

// SchedulableJobs lists the enabled jobs of deployed projects.
func SchedulableJobs(q Q) ([]Job, error) {
	return all[Job](q, `SELECT j.* FROM jobs j JOIN projects p ON p.id = j.project_id
		WHERE j.enabled AND p.current_deployment_id IS NOT NULL`)
}

// SaveJob inserts the job if it has no id yet, else updates it.
func SaveJob(q Q, j *Job) (err error) {
	if j.ID == 0 {
		j.ID, err = insert(q, `INSERT INTO jobs (project_id, name, kind, doc_path, schedule_spec, command_json, schedule,
			timeout_seconds, memory, render_docs_after, enabled) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			j.ProjectID, j.Name, j.Kind, j.DocPath, j.ScheduleSpec, j.CommandJSON, j.Schedule, j.TimeoutSeconds, j.Memory,
			j.RenderDocsAfter, j.Enabled)
		return err
	}
	return exec(q, `UPDATE jobs SET schedule_spec = ?, command_json = ?, schedule = ?, timeout_seconds = ?, memory = ?,
		render_docs_after = ?, enabled = ? WHERE id = ?`,
		j.ScheduleSpec, j.CommandJSON, j.Schedule, j.TimeoutSeconds, j.Memory, j.RenderDocsAfter, j.Enabled, j.ID)
}

// SetSchedule sets or ("") removes a job's calendar schedule.
func SetSchedule(q Q, jobID int64, spec Text) error {
	if spec != "" {
		return exec(q, "UPDATE jobs SET schedule_spec = ?, enabled = 1 WHERE id = ?", spec, jobID)
	}
	return exec(q, "UPDATE jobs SET schedule_spec = NULL WHERE id = ?", jobID)
}

func ToggleJob(q Q, jobID int64) error {
	return exec(q, "UPDATE jobs SET enabled = NOT enabled WHERE id = ?", jobID)
}

func DeleteJob(q Q, id int64) error { return exec(q, "DELETE FROM jobs WHERE id = ?", id) }

func RunByID(q Q, id int64) (*Run, error) {
	return one[Run](q, "SELECT * FROM runs WHERE id = ?", id)
}

// Runs lists a job's runs, newest first. limit < 0 means all.
func Runs(q Q, jobID int64, limit int) ([]Run, error) {
	return all[Run](q, "SELECT * FROM runs WHERE job_id = ? ORDER BY id DESC LIMIT ?", jobID, limit)
}

// LastRun is a job's newest run, nil if it never ran.
func LastRun(q Q, jobID int64) (*Run, error) {
	return one[Run](q, "SELECT * FROM runs WHERE job_id = ? ORDER BY id DESC LIMIT 1", jobID)
}

// ActiveRun is the queued or running one of a job, nil if there is none.
func ActiveRun(q Q, jobID int64) (*Run, error) {
	return one[Run](q, "SELECT * FROM runs WHERE job_id = ? AND "+activeRun+" ORDER BY id LIMIT 1", jobID)
}

// ActiveRuns lists all runs that aren't finished.
func ActiveRuns(q Q) ([]Run, error) { return all[Run](q, "SELECT * FROM runs WHERE "+activeRun) }

// RunIDs lists the ids of all runs of a project's jobs.
func RunIDs(q Q, projectID int64) ([]int64, error) {
	return all[int64](q, "SELECT r.id FROM runs r JOIN jobs j ON j.id = r.job_id WHERE j.project_id = ?", projectID)
}

// InsertRun fills in the id and creation time.
func InsertRun(q Q, r *Run) (err error) {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = Now()
	}
	r.ID, err = insert(q, `INSERT INTO runs (job_id, "trigger", status, exit_code, container_id, error, log_path, created_at,
		started_at, finished_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.JobID, r.Trigger, r.Status, r.ExitCode, r.ContainerID, r.Error, r.LogPath, r.CreatedAt, r.StartedAt, r.FinishedAt)
	return err
}

func SetRunLog(q Q, id int64, path string) error {
	return exec(q, "UPDATE runs SET log_path = ? WHERE id = ?", path, id)
}

func StartRun(q Q, id int64, at Time) error {
	return exec(q, "UPDATE runs SET status = 'running', started_at = ? WHERE id = ?", at, id)
}

func SetRunContainer(q Q, id int64, container Text) error {
	return exec(q, "UPDATE runs SET container_id = ? WHERE id = ?", container, id)
}

func FinishRun(q Q, id int64, status string, exitCode *int, errText Text) error {
	return exec(q, "UPDATE runs SET status = ?, exit_code = ?, error = ?, finished_at = ?, container_id = NULL WHERE id = ?",
		status, exitCode, errText, Now(), id)
}

// PruneRuns deletes a job's finished runs except the newest keep, and returns
// the ids of the deleted ones.
func PruneRuns(q Q, jobID int64, keep int) ([]int64, error) {
	return all[int64](q, "DELETE FROM runs WHERE NOT ("+activeRun+`) AND id IN
		(SELECT id FROM runs WHERE job_id = ? ORDER BY id DESC LIMIT -1 OFFSET ?) RETURNING id`, jobID, keep)
}

// ---- secrets and tokens -----------------------------------------------------------------------

func Secrets(q Q, projectID int64) ([]Secret, error) {
	return all[Secret](q, `SELECT * FROM secrets WHERE project_id = ? ORDER BY "key"`, projectID)
}

func SetSecret(q Q, projectID int64, key, valueEnc string) error {
	return exec(q, `INSERT INTO secrets (project_id, "key", value_enc) VALUES (?, ?, ?)
		ON CONFLICT (project_id, "key") DO UPDATE SET value_enc = excluded.value_enc`, projectID, key, valueEnc)
}

func DeleteSecret(q Q, projectID int64, key string) error {
	return exec(q, `DELETE FROM secrets WHERE project_id = ? AND "key" = ?`, projectID, key)
}

func APITokens(q Q, userID int64) ([]APIToken, error) {
	return all[APIToken](q, "SELECT * FROM api_tokens WHERE user_id = ? ORDER BY id DESC", userID)
}

func APITokenByHash(q Q, hash string) (*APIToken, error) {
	return one[APIToken](q, "SELECT * FROM api_tokens WHERE token_hash = ?", hash)
}

// InsertAPIToken fills in the id and creation time.
func InsertAPIToken(q Q, t *APIToken) (err error) {
	t.CreatedAt = Now()
	t.ID, err = insert(q, `INSERT INTO api_tokens (user_id, name, token_hash, prefix, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)`, t.UserID, t.Name, t.TokenHash, t.Prefix, t.CreatedAt, t.ExpiresAt)
	return err
}

func TouchAPIToken(q Q, id int64) error {
	return exec(q, "UPDATE api_tokens SET last_used_at = ? WHERE id = ?", Now(), id)
}

// DeleteAPIToken only deletes a token of this user.
func DeleteAPIToken(q Q, id, userID int64) error {
	return exec(q, "DELETE FROM api_tokens WHERE id = ? AND user_id = ?", id, userID)
}

func OIDCTokenByID(q Q, id string) (*OIDCToken, error) {
	return one[OIDCToken](q, "SELECT * FROM oidc_tokens WHERE id = ?", id)
}

// InsertOIDCToken also purges the tokens of expired sessions.
func InsertOIDCToken(q Q, t *OIDCToken) error {
	if err := exec(q, "DELETE FROM oidc_tokens WHERE session_expires_at < ?", Now()); err != nil {
		return err
	}
	return exec(q, `INSERT INTO oidc_tokens (id, user_id, site, access_token_enc, refresh_token_enc, expires_at,
		session_expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ID, t.UserID, t.Site, t.AccessTokenEnc, t.RefreshTokenEnc, t.ExpiresAt, t.SessionExpiresAt, Now())
}

func UpdateOIDCToken(q Q, t *OIDCToken) error {
	return exec(q, "UPDATE oidc_tokens SET access_token_enc = ?, refresh_token_enc = ?, expires_at = ? WHERE id = ?",
		t.AccessTokenEnc, t.RefreshTokenEnc, t.ExpiresAt, t.ID)
}

func DeleteOIDCToken(q Q, id string) error {
	return exec(q, "DELETE FROM oidc_tokens WHERE id = ?", id)
}

// EndSession makes a session invalid everywhere, also for a copy of its cookie.
// After expires the cookie is too old anyway and nothing has to be remembered.
func EndSession(q Q, id string, expires time.Time) error {
	if err := exec(q, "DELETE FROM ended_sessions WHERE expires_at < ?", time.Now().Unix()); err != nil {
		return err
	}
	return exec(q, "INSERT OR REPLACE INTO ended_sessions (id, expires_at) VALUES (?, ?)", id, expires.Unix())
}

func SessionEnded(q Q, id string) (bool, error) {
	var n int
	err := q.Get(&n, "SELECT count(*) FROM ended_sessions WHERE id = ?", id)
	return n > 0, err
}
