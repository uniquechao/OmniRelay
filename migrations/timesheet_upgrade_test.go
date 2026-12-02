package migrations

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestTimesheetUpgradeKeepsReports(t *testing.T) {
	dsn := os.Getenv("OMNIRELAY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	run := func(sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	run("CREATE SCHEMA timesheet_upgrade; SET LOCAL search_path=timesheet_upgrade")
	changes, err := readMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range changes[:51] {
		run(change.sql)
	}
	run(`INSERT INTO accounts(tenant_key,app_id,id,open_id) VALUES('tenant','app','member','ou_member');
		INSERT INTO project_members(tenant_key,app_id,project_id,account_id,member_id,role) VALUES
		('tenant','app','a','member','u','member'),('tenant','app','b','member','u','member');
		INSERT INTO project_member_reports(tenant_key,app_id,project_id,account_id,work_date,note,version,updated_at) VALUES
		('tenant','app','a','member','2026-11-30','原日报甲',3,'2026-11-30T11:00:00Z'),
		('tenant','app','b','member','2026-11-30','原日报乙',8,'2026-11-30T12:00:00Z');`)
	run(changes[51].sql)
	var legacyGone bool
	var reports, entries, valid int
	err = tx.QueryRow(ctx, `SELECT to_regclass('project_member_reports') IS NULL,
		(SELECT count(*) FROM timesheet_reports WHERE account_id='member' AND channel='legacy' AND submitted_at='2026-11-30T12:00:00Z'),
		(SELECT count(*) FROM timesheet_entries),
		(SELECT count(*) FROM timesheet_entries WHERE units=0 AND status='historical' AND plan='' AND
		 ((project_id='a' AND position=0 AND version=3 AND work='原日报甲' AND updated_at='2026-11-30T11:00:00Z') OR
		  (project_id='b' AND position=1 AND version=8 AND work='原日报乙' AND updated_at='2026-11-30T12:00:00Z')))`).Scan(&legacyGone, &reports, &entries, &valid)
	if err != nil || !legacyGone || reports != 1 || entries != 2 || valid != 2 {
		t.Fatalf("migration: old removed=%v, reports=%d, entries=%d, preserved=%d, err=%v", legacyGone, reports, entries, valid, err)
	}
}
