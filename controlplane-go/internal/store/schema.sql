-- The schema of Alembic revision 0007 (the last Python version), for new installs.
CREATE TABLE alembic_version (
	version_num VARCHAR(32) NOT NULL, 
	CONSTRAINT alembic_version_pkc PRIMARY KEY (version_num)
);

CREATE TABLE apps (
	project_id INTEGER NOT NULL, 
	state VARCHAR(16) NOT NULL, 
	container_id VARCHAR(80), 
	started_at DATETIME, 
	last_activity DATETIME, 
	error TEXT, 
	PRIMARY KEY (project_id), 
	FOREIGN KEY(project_id) REFERENCES projects (id) ON DELETE CASCADE
);

CREATE TABLE deployments (
	id INTEGER NOT NULL, 
	project_id INTEGER NOT NULL, 
	status VARCHAR(16) NOT NULL, 
	"trigger" VARCHAR(16) NOT NULL, 
	commit_sha VARCHAR(64), 
	commit_message TEXT, 
	image_tag VARCHAR(255), 
	manifest_json TEXT, 
	error TEXT, 
	log_path VARCHAR(1024) NOT NULL, 
	created_at DATETIME NOT NULL, 
	finished_at DATETIME, 
	PRIMARY KEY (id), 
	FOREIGN KEY(project_id) REFERENCES projects (id) ON DELETE CASCADE
);

CREATE TABLE jobs (
	id INTEGER NOT NULL, 
	project_id INTEGER NOT NULL, 
	name VARCHAR(64) NOT NULL, 
	command_json TEXT NOT NULL, 
	schedule VARCHAR(128), 
	timeout_seconds INTEGER NOT NULL, 
	memory VARCHAR(16) NOT NULL, 
	render_docs_after BOOLEAN NOT NULL, 
	enabled BOOLEAN NOT NULL, kind VARCHAR(16) DEFAULT 'command' NOT NULL, doc_path VARCHAR(1024), schedule_spec TEXT, 
	PRIMARY KEY (id), 
	FOREIGN KEY(project_id) REFERENCES projects (id) ON DELETE CASCADE, 
	UNIQUE (project_id, name)
);

CREATE TABLE project_access (
	user_id INTEGER NOT NULL, 
	project_id INTEGER NOT NULL, role VARCHAR(16) DEFAULT 'viewer' NOT NULL, 
	PRIMARY KEY (user_id, project_id), 
	FOREIGN KEY(project_id) REFERENCES projects (id) ON DELETE CASCADE, 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);

CREATE TABLE secrets (
	id INTEGER NOT NULL, 
	project_id INTEGER NOT NULL, 
	"key" VARCHAR(128) NOT NULL, 
	value_enc TEXT NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(project_id) REFERENCES projects (id) ON DELETE CASCADE, 
	UNIQUE (project_id, "key")
);

CREATE TABLE runs (
	id INTEGER NOT NULL, 
	job_id INTEGER NOT NULL, 
	"trigger" VARCHAR(16) NOT NULL, 
	status VARCHAR(16) NOT NULL, 
	exit_code INTEGER, 
	container_id VARCHAR(80), 
	error TEXT, 
	log_path VARCHAR(1024) NOT NULL, 
	created_at DATETIME NOT NULL, 
	started_at DATETIME, 
	finished_at DATETIME, 
	PRIMARY KEY (id), 
	FOREIGN KEY(job_id) REFERENCES jobs (id) ON DELETE CASCADE
);

CREATE TABLE api_tokens (
	id INTEGER NOT NULL, 
	user_id INTEGER NOT NULL, 
	name VARCHAR(64) NOT NULL, 
	token_hash VARCHAR(64) NOT NULL, 
	prefix VARCHAR(16) NOT NULL, 
	created_at DATETIME NOT NULL, 
	expires_at DATETIME, 
	last_used_at DATETIME, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE, 
	UNIQUE (token_hash)
);

CREATE TABLE "users" (
	id INTEGER NOT NULL, 
	username VARCHAR(64) NOT NULL, 
	password_hash VARCHAR(255), 
	is_admin BOOLEAN NOT NULL, 
	session_version INTEGER NOT NULL, 
	created_at DATETIME NOT NULL, 
	auth_source VARCHAR(16) DEFAULT 'local' NOT NULL, 
	external_id VARCHAR(255), 
	email VARCHAR(255), 
	last_login_at DATETIME, 
	is_publisher BOOLEAN DEFAULT 0 NOT NULL, 
	PRIMARY KEY (id), 
	CONSTRAINT uq_users_external_id UNIQUE (external_id), 
	UNIQUE (username)
);

CREATE TABLE project_invites (
	id INTEGER NOT NULL, 
	project_id INTEGER NOT NULL, 
	username VARCHAR(255) NOT NULL, 
	role VARCHAR(16) NOT NULL, 
	invited_by_id INTEGER, 
	created_at DATETIME NOT NULL, audience VARCHAR(16) DEFAULT 'internal' NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(project_id) REFERENCES projects (id) ON DELETE CASCADE, 
	FOREIGN KEY(invited_by_id) REFERENCES users (id) ON DELETE SET NULL, 
	UNIQUE (project_id, username)
);

CREATE TABLE "projects" (
	id INTEGER NOT NULL, 
	name VARCHAR(64) NOT NULL, 
	description TEXT NOT NULL, 
	git_url VARCHAR(1024) NOT NULL, 
	branch VARCHAR(255) NOT NULL, 
	git_username VARCHAR(255), 
	git_token_enc TEXT, 
	ssh_key_enc TEXT, 
	visibility VARCHAR(16) NOT NULL, 
	webhook_secret VARCHAR(64) NOT NULL, 
	poll_interval_minutes INTEGER, 
	last_polled_at DATETIME, 
	current_deployment_id INTEGER, 
	created_at DATETIME NOT NULL, 
	owner_id INTEGER, 
	internet BOOLEAN DEFAULT 0 NOT NULL, 
	PRIMARY KEY (id), 
	CONSTRAINT fk_projects_owner_id_users FOREIGN KEY(owner_id) REFERENCES users (id) ON DELETE SET NULL, 
	FOREIGN KEY(current_deployment_id) REFERENCES deployments (id) ON DELETE SET NULL, 
	UNIQUE (name)
);

CREATE TABLE oidc_tokens (
	id VARCHAR(64) NOT NULL, 
	user_id INTEGER NOT NULL, 
	site VARCHAR(16) NOT NULL, 
	access_token_enc TEXT NOT NULL, 
	refresh_token_enc TEXT, 
	expires_at DATETIME NOT NULL, 
	session_expires_at DATETIME NOT NULL, 
	created_at DATETIME NOT NULL, 
	PRIMARY KEY (id), 
	FOREIGN KEY(user_id) REFERENCES users (id) ON DELETE CASCADE
);

CREATE INDEX ix_deployments_project_id ON deployments (project_id);

CREATE INDEX ix_jobs_project_id ON jobs (project_id);

CREATE INDEX ix_secrets_project_id ON secrets (project_id);

CREATE INDEX ix_runs_job_id ON runs (job_id);

CREATE INDEX ix_api_tokens_user_id ON api_tokens (user_id);

CREATE INDEX ix_project_invites_project_id ON project_invites (project_id);

CREATE INDEX ix_oidc_tokens_user_id ON oidc_tokens (user_id);

CREATE INDEX ix_oidc_tokens_session_expires_at ON oidc_tokens (session_expires_at);
