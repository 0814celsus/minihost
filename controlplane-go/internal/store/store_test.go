package store

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
)

func open(t *testing.T, path string) *DB {
	t.Helper()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, db *DB, table string) (n int) {
	t.Helper()
	must(t, db.Get(&n, "SELECT count(*) FROM "+table))
	return n
}

// seed creates one of everything and returns the project and its job.
func seed(t *testing.T, db *DB) (*Project, *Job) {
	t.Helper()
	u := &User{Username: "ann", IsAdmin: true}
	must(t, InsertUser(db, u))
	p := &Project{Name: "sales", GitURL: "/x.git", Branch: "main", Visibility: Restricted, WebhookSecret: "s", OwnerID: ID(u.ID)}
	must(t, InsertProject(db, p))
	d := &Deployment{ProjectID: p.ID, Status: Success, Trigger: "manual"}
	must(t, InsertDeployment(db, d))
	must(t, SetCurrentDeployment(db, p.ID, ID(d.ID)))
	p.CurrentDeploymentID = ID(d.ID)
	j := &Job{ProjectID: p.ID, Name: "etl", Kind: KindCommand, CommandJSON: "[]", TimeoutSeconds: 60, Memory: "1g", Enabled: true}
	must(t, SaveJob(db, j))
	must(t, InsertRun(db, &Run{JobID: j.ID, Trigger: "manual", Status: Success}))
	must(t, SetSecret(db, p.ID, "K", "v"))
	must(t, AddApp(db, p.ID))
	must(t, SetGrant(db, u.ID, p.ID, RoleViewer))
	must(t, SetInvite(db, Invite{ProjectID: p.ID, Username: "bob", Role: RoleViewer, Audience: "internal", InvitedByID: ID(u.ID)}))
	return p, j
}

func TestReopenAndCascade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "with space?.sqlite")
	db := open(t, path)
	p, _ := seed(t, db)
	must(t, db.Close())
	db = open(t, path)
	got, err := ProjectByName(db, "sales")
	must(t, err)
	if *got != *p {
		t.Errorf("project changed:\n%+v\n%+v", *got, *p)
	}
	must(t, DeleteProject(db, p.ID))
	for _, table := range []string{"projects", "deployments", "jobs", "runs", "secrets", "apps", "project_access", "project_invites"} {
		if n := count(t, db, table); n != 0 {
			t.Errorf("%d rows left in %s", n, table)
		}
	}
	if count(t, db, "users") != 1 {
		t.Error("deleting a project deleted its owner")
	}
}

func TestDeletingAUserKeepsTheirProject(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "db"))
	p, _ := seed(t, db)
	must(t, DeleteUser(db, int64(p.OwnerID)))
	got, err := ProjectByID(db, p.ID)
	must(t, err)
	if got == nil || got.OwnerID != 0 {
		t.Errorf("project = %+v", got)
	}
}

func TestMissingRowsAreNil(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "db"))
	if u, err := UserByID(db, 1); u != nil || err != nil {
		t.Errorf("UserByID = %v, %v", u, err)
	}
	if d, err := Current(db, &Project{}); d != nil || err != nil {
		t.Errorf("Current = %v, %v", d, err)
	}
}

// A migration that rebuilds a table must not cascade-delete dependent rows.
func TestMigrationKeepsDependentRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db := open(t, path)
	seed(t, db)
	must(t, db.Close())
	migrations = append(migrations, struct{ revision, sql string }{"0008", `
		CREATE TABLE new_jobs AS SELECT * FROM jobs; DROP TABLE jobs; ALTER TABLE new_jobs RENAME TO jobs;
		CREATE UNIQUE INDEX jobs_id ON jobs (id);`})
	defer func() { migrations = nil }()
	db = open(t, path)
	for _, table := range []string{"jobs", "runs", "deployments"} {
		if n := count(t, db, table); n != 1 {
			t.Errorf("%d rows in %s", n, table)
		}
	}
	var on int
	must(t, db.Get(&on, "PRAGMA foreign_keys"))
	if on != 1 {
		t.Error("foreign keys stayed off")
	}
	must(t, db.Close())
	migrations = nil
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Errorf("opened a newer database: %v", err)
	}
}

func TestRefusesOldSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db := open(t, path)
	must(t, exec(db, "UPDATE alembic_version SET version_num = '0006'"))
	must(t, db.Close())
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "too old") {
		t.Errorf("Open = %v", err)
	}
}

func TestPruneRuns(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "db"))
	_, j := seed(t, db) // run 1
	for _, status := range []string{Running, Success, Failed, Success} {
		must(t, InsertRun(db, &Run{JobID: j.ID, Trigger: "manual", Status: status}))
	}
	ids, err := PruneRuns(db, j.ID, 2)
	must(t, err)
	if len(ids) != 2 || count(t, db, "runs") != 3 { // 1 and 3 go; 2 is still running
		t.Errorf("pruned %v", ids)
	}
}

func TestTxRollsBack(t *testing.T) {
	db := open(t, filepath.Join(t.TempDir(), "db"))
	_ = db.Tx(func(tx *sqlx.Tx) error {
		must(t, InsertUser(tx, &User{Username: "x"}))
		return errRollback
	})
	if count(t, db, "users") != 0 {
		t.Error("failed transaction was committed")
	}
}

var errRollback = &rollback{}

type rollback struct{}

func (*rollback) Error() string { return "rollback" }
