package acid_test

import (
	"context"
	"io/fs"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/dericbi/sokofiti/backend/migrations"
)

// schemaShape is every table, column, constraint and index of this test's schema, as text.
func (r *rig) schemaShape() string {
	r.t.Helper()
	var parts []string
	for _, q := range []string{
		`SELECT table_name || '.' || column_name || ' ' || data_type || ' ' || is_nullable || ' ' || COALESCE(column_default, '') FROM information_schema.columns WHERE table_schema = current_schema()`,
		`SELECT conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid) FROM pg_constraint WHERE connamespace = current_schema()::regnamespace`,
		`SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema()`,
		`SELECT tgname || ' ' || tgrelid::regclass FROM pg_trigger WHERE NOT tgisinternal AND tgrelid::regclass::TEXT IN (SELECT tablename FROM pg_tables WHERE schemaname = current_schema())`,
	} {
		rows, err := r.st.DB.Query(q)
		if err != nil {
			r.t.Fatalf("%s: %v", q, err)
		}
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			parts = append(parts, s)
		}
		rows.Close()
	}
	sort.Strings(parts)
	return strings.Join(parts, "\n")
}

// Applying every migration to an empty database works, and applying them all again changes nothing at all.
func TestMigrationsApplyToAnEmptyDatabaseAndRerunIsANoOp(t *testing.T) {
	r := newRig(t) // newRig already applied them once
	first := r.schemaShape()
	if len(first) < 1000 {
		t.Fatalf("suspiciously small schema (%d bytes)", len(first))
	}
	for i := 0; i < 2; i++ {
		if err := r.st.Migrate(context.Background(), migrations.FS); err != nil {
			t.Fatalf("re-run %d: %v", i+1, err)
		}
	}
	if again := r.schemaShape(); again != first {
		t.Fatal("re-running the migrations changed the schema")
	}
}

// The release that adds the constraints meets a database that already holds data. Seed it on the schema as it
// was BEFORE 0012, then apply the rest: it must validate against real rows, keep every row, and be re-runnable.
func TestMigrationsApplyOverASeededDatabase(t *testing.T) {
	base := newRigNoMigrate(t)
	old := fstest.MapFS{}
	names, _ := fs.Glob(migrations.FS, "*.sql")
	for _, n := range names {
		if n < "0012" {
			b, _ := fs.ReadFile(migrations.FS, n)
			old[n] = &fstest.MapFile{Data: b}
		}
	}
	if len(old) == 0 || len(old) == len(names) {
		t.Fatalf("expected a strict subset of migrations, got %d of %d", len(old), len(names))
	}
	if err := base.st.Migrate(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	base.richWorld() // real rows written by the real reducers on the old schema
	want := base.dump()

	if err := base.st.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("the new migrations do not apply over existing data: %v", err)
	}
	diffDumps(t, "after migrating", want, base.dump())
	base.invariantsHold()
	if err := base.st.Migrate(context.Background(), migrations.FS); err != nil {
		t.Fatalf("second run: %v", err)
	}
}

// Every shipped migration is expand/contract safe or carries a reviewed "destructive-ok" reason.
func TestEveryShippedMigrationIsSafeOrReviewed(t *testing.T) {
	names, _ := fs.Glob(migrations.FS, "*.sql")
	all := map[string]string{}
	for _, n := range names {
		b, _ := fs.ReadFile(migrations.FS, n)
		all[n] = string(b)
	}
	for _, n := range names {
		var later []string
		for _, m := range names {
			if m > n {
				later = append(later, all[m])
			}
		}
		for _, v := range migrations.Lint(n, all[n], later...) {
			t.Errorf("unreviewed risky migration statement: %s\n  (if intended, add a line above it: -- destructive-ok: <why this is safe>)", v)
		}
	}
}

// The linter itself: each risky statement is caught, each safe one is not, and a reviewed one passes.
func TestMigrationLinterCatchesWhatItShould(t *testing.T) {
	bad := map[string]string{
		"drop table":      `DROP TABLE users;`,
		"drop column":     `ALTER TABLE users DROP COLUMN phone;`,
		"truncate":        `TRUNCATE events_applied;`,
		"delete":          `DELETE FROM users WHERE true;`,
		"rename":          `ALTER TABLE users RENAME TO people;`,
		"rename column":   `ALTER TABLE users RENAME COLUMN phone TO msisdn;`,
		"type change":     `ALTER TABLE users ALTER COLUMN age TYPE BIGINT;`,
		"set not null":    `ALTER TABLE users ALTER COLUMN age SET NOT NULL;`,
		"not null add":    `ALTER TABLE users ADD COLUMN tier TEXT NOT NULL;`,
		"drop constraint": `ALTER TABLE users DROP CONSTRAINT users_age_chk;`,
		"drop index":      `DROP INDEX users_phone_idx;`,
		"drop trigger":    `DROP TRIGGER IF EXISTS t ON users;`,
	}
	for name, sql := range bad {
		if len(migrations.Lint("x.sql", sql)) == 0 {
			t.Errorf("%s: not caught", name)
		}
	}
	good := map[string]string{
		"create table":         `CREATE TABLE IF NOT EXISTS a (id INT);`,
		"add nullable":         `ALTER TABLE users ADD COLUMN IF NOT EXISTS tier TEXT;`,
		"add not null default": `ALTER TABLE users ADD COLUMN IF NOT EXISTS tier TEXT NOT NULL DEFAULT 'basic';`,
		"index":                `CREATE INDEX IF NOT EXISTS a_idx ON a (id);`,
		"redefine constraint":  "ALTER TABLE a DROP CONSTRAINT IF EXISTS a_chk;\nALTER TABLE a ADD CONSTRAINT a_chk CHECK (id > 0);",
		"redefine trigger":     "DROP TRIGGER IF EXISTS t ON a;\nCREATE TRIGGER t BEFORE UPDATE ON a FOR EACH ROW EXECUTE FUNCTION f();",
		"reviewed":             "-- destructive-ok: column unused since release 14, verified in prod logs\nALTER TABLE users DROP COLUMN legacy;",
		"function body":        "CREATE FUNCTION f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN DELETE FROM x; RETURN NEW; END $$;",
	}
	for name, sql := range good {
		if v := migrations.Lint("x.sql", sql); len(v) != 0 {
			t.Errorf("%s: wrongly flagged: %v", name, v)
		}
	}
}
