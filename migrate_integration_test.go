//go:build integration

package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "github.com/lib/pq"
)

// Requires two reachable Postgres instances. Set:
//
//	MIGRATE_SOURCE_CONN=postgres://postgres:rootpassword@localhost:5432/postgres?sslmode=disable
//	MIGRATE_TARGET_CONN=postgres://postgres:rootpassword@localhost:5433/postgres?sslmode=disable
//
// Run: go test -tags integration -run TestMigration_EndToEnd ./...
func TestMigration_EndToEnd(t *testing.T) {
	srcConn := os.Getenv("MIGRATE_SOURCE_CONN")
	tgtConn := os.Getenv("MIGRATE_TARGET_CONN")
	if srcConn == "" || tgtConn == "" {
		t.Skip("MIGRATE_SOURCE_CONN / MIGRATE_TARGET_CONN not set")
	}

	sdb, err := sql.Open("postgres", srcConn)
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	sdb.Exec(`DROP DATABASE IF EXISTS mige2e WITH (FORCE)`)
	sdb.Exec(`DROP ROLE IF EXISTS mige2e`)
	if _, err := sdb.Exec(`CREATE ROLE mige2e LOGIN PASSWORD 'pw'`); err != nil {
		t.Fatal(err)
	}
	if _, err := sdb.Exec(`CREATE DATABASE mige2e OWNER mige2e`); err != nil {
		t.Fatal(err)
	}

	seedConn, err := connStrWithDB(srcConn, "mige2e")
	if err != nil {
		t.Fatal(err)
	}
	seed, err := sql.Open("postgres", seedConn)
	if err != nil {
		t.Fatal(err)
	}
	defer seed.Close()
	if _, err := seed.Exec(`CREATE TABLE widgets (id int PRIMARY KEY); INSERT INTO widgets VALUES (1),(2),(3)`); err != nil {
		t.Fatal(err)
	}

	tdb, _ := sql.Open("postgres", tgtConn)
	defer tdb.Close()
	tdb.Exec(`DROP DATABASE IF EXISTS mige2e WITH (FORCE)`)

	cfg := &Config{Servers: []DatabaseServer{
		{
			Name:                 "src",
			RootConnectionString: srcConn,
			Databases: []DatabaseConfig{{
				Database: "mige2e", User: "mige2e", Password: "pw",
				Migrate: &MigrateConfig{TargetServer: "tgt", ConfirmDrop: true},
			}},
		},
		{Name: "tgt", RootConnectionString: tgtConn, Databases: []DatabaseConfig{}},
	}}

	path := filepath.Join(t.TempDir(), "config.json")
	out, _ := json.MarshalIndent(cfg, "", "  ")
	os.WriteFile(path, out, 0600)

	runMigration(cfg, 0, cfg.Servers[0], 0, cfg.Servers[0].Databases[0], path)

	var got Config
	data, _ := os.ReadFile(path)
	json.Unmarshal(data, &got)
	// A clean success moves the entry onto the target server.
	if len(got.Servers[0].Databases) != 0 || len(got.Servers[1].Databases) != 1 ||
		got.Servers[1].Databases[0].Database != "mige2e" || got.Servers[1].Databases[0].Migrate != nil {
		t.Fatalf("migration not completed cleanly: src=%+v tgt=%+v", got.Servers[0].Databases, got.Servers[1].Databases)
	}

	tgtDBConn, _ := connStrWithDB(tgtConn, "mige2e")
	vdb, err := sql.Open("postgres", tgtDBConn)
	if err != nil {
		t.Fatal(err)
	}
	defer vdb.Close()
	var n int
	if err := vdb.QueryRow(`SELECT count(*) FROM widgets`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("expected 3 rows on target, got %d", n)
	}

	var exists bool
	sdb.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname='mige2e')`).Scan(&exists)
	if exists {
		t.Fatal("expected source database to be dropped")
	}
}

// psql exits 0 after failed statements, and row counts can still match, so a
// restore error has to fail the migration: the source must survive even with
// ConfirmDrop, and the incomplete copy must go.
func TestMigration_RestoreErrorFails(t *testing.T) {
	srcConn := os.Getenv("MIGRATE_SOURCE_CONN")
	tgtConn := os.Getenv("MIGRATE_TARGET_CONN")
	if srcConn == "" || tgtConn == "" {
		t.Skip("MIGRATE_SOURCE_CONN / MIGRATE_TARGET_CONN not set")
	}
	sdb, err := sql.Open("postgres", srcConn)
	if err != nil {
		t.Fatal(err)
	}
	defer sdb.Close()
	tdb, err := sql.Open("postgres", tgtConn)
	if err != nil {
		t.Fatal(err)
	}
	defer tdb.Close()
	cleanup := func() {
		for _, db := range []*sql.DB{sdb, tdb} {
			db.Exec(`DROP DATABASE IF EXISTS migerr WITH (FORCE)`)
			db.Exec(`DROP ROLE IF EXISTS migerr`)
		}
		sdb.Exec(`DROP ROLE IF EXISTS migerr_reader`)
	}
	cleanup()
	defer cleanup()
	for _, q := range []string{
		`CREATE ROLE migerr LOGIN PASSWORD 'pw'`,
		`CREATE ROLE migerr_reader`, // not on the target, so the GRANT fails there
		`CREATE DATABASE migerr OWNER migerr`,
	} {
		if _, err := sdb.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	seedConn, err := connStrWithDB(srcConn, "migerr")
	if err != nil {
		t.Fatal(err)
	}
	seed, err := sql.Open("postgres", seedConn)
	if err != nil {
		t.Fatal(err)
	}
	_, err = seed.Exec(`CREATE TABLE widgets (id int); INSERT INTO widgets VALUES (1); GRANT SELECT ON widgets TO migerr_reader`)
	seed.Close()
	if err != nil {
		t.Fatal(err)
	}

	cfg := Config{Servers: []DatabaseServer{
		{Name: "src", RootConnectionString: srcConn,
			Databases: []DatabaseConfig{{Database: "migerr", User: "migerr", Password: "pw",
				Migrate: &MigrateConfig{TargetServer: "tgt", ConfirmDrop: true}}}},
		{Name: "tgt", RootConnectionString: tgtConn},
	}}
	path := writeTempConfig(t, cfg)
	runMigration(&cfg, 0, cfg.Servers[0], 0, cfg.Servers[0].Databases[0], path)

	left := readConfig(t, path).Servers[0].Databases
	if len(left) != 1 || left[0].Migrate == nil || left[0].Migrate.Completed || !strings.Contains(left[0].Migrate.Error, "migerr_reader") {
		t.Errorf("want the restore error recorded, got %+v", left)
	}
	for _, c := range []struct {
		name string
		db   *sql.DB
		want bool
	}{{"source", sdb, true}, {"target", tdb, false}} {
		var exists bool
		if err := c.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname='migerr')`).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists != c.want {
			t.Errorf("%s database exists = %v, want %v", c.name, exists, c.want)
		}
	}
}

// A migration that fails after creating the target must remove that copy, so
// the recorded error stays the real cause and a retry starts clean.
func TestMigration_FailureRemovesIncompleteTarget(t *testing.T) {
	tgtConn := os.Getenv("MIGRATE_TARGET_CONN")
	if tgtConn == "" {
		t.Skip("MIGRATE_TARGET_CONN not set")
	}
	tdb, err := sql.Open("postgres", tgtConn)
	if err != nil {
		t.Fatal(err)
	}
	defer tdb.Close()
	cleanup := func() {
		tdb.Exec(`DROP DATABASE IF EXISTS migfail WITH (FORCE)`)
		tdb.Exec(`DROP ROLE IF EXISTS migfail`)
	}
	cleanup()
	defer cleanup()

	cfg := Config{Servers: []DatabaseServer{
		// Nothing listens here, and there is no backup to fall back to.
		{Name: "dead-src", RootConnectionString: "postgres://postgres:x@127.0.0.1:1/postgres?sslmode=disable&connect_timeout=2",
			Databases: []DatabaseConfig{{Database: "migfail", User: "migfail", Password: "pw",
				Migrate: &MigrateConfig{TargetServer: "tgt"}}}},
		{Name: "tgt", RootConnectionString: tgtConn},
	}}
	path := writeTempConfig(t, cfg)

	for attempt := 0; attempt < 2; attempt++ {
		runMigration(&cfg, 0, cfg.Servers[0], 0, cfg.Servers[0].Databases[0], path)

		got := readConfig(t, path).Servers[0].Databases[0].Migrate
		if got == nil || got.Completed || !strings.Contains(got.Error, "no backup found") {
			t.Fatalf("attempt %d: want the real cause recorded, got %+v", attempt, got)
		}
		var exists bool
		if err := tdb.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname='migfail')`).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Fatalf("attempt %d: incomplete target database was left behind", attempt)
		}
	}
}

// LiveOnly must never replace an unreachable source with an old backup.
func TestMigration_LiveOnlySkipsBackup(t *testing.T) {
	tgtConn := os.Getenv("MIGRATE_TARGET_CONN")
	if tgtConn == "" {
		t.Skip("MIGRATE_TARGET_CONN not set")
	}
	cfg := Config{Servers: []DatabaseServer{
		{Name: "dead-src", RootConnectionString: "postgres://postgres:x@127.0.0.1:1/postgres?sslmode=disable&connect_timeout=2",
			Databases: []DatabaseConfig{{Database: "miglive", User: "miglive", Password: "pw",
				Migrate: &MigrateConfig{TargetServer: "tgt", LiveOnly: true}}}},
		{Name: "tgt", RootConnectionString: tgtConn},
	}}
	path := writeTempConfig(t, cfg)
	runMigration(&cfg, 0, cfg.Servers[0], 0, cfg.Servers[0].Databases[0], path)
	got := readConfig(t, path).Servers[0].Databases[0].Migrate
	if got == nil || got.Completed || !strings.Contains(got.Error, "pg_dump") || strings.Contains(got.Error, "backup") {
		t.Fatalf("want the pg_dump error, got %+v", got)
	}
}

// pgCommand must run the client matching each server's major version, or
// pg_dump aborts on a newer server. Needs the versioned client directories
// (as in the Docker image), e.g. /usr/libexec/postgresql18.
func TestPgCommand_PicksServerVersion(t *testing.T) {
	for _, env := range []string{"MIGRATE_SOURCE_CONN", "MIGRATE_TARGET_CONN"} {
		conn := os.Getenv(env)
		if conn == "" {
			t.Skipf("%s not set", env)
		}
		major := serverMajor(conn)
		if major == 0 {
			t.Fatalf("%s: could not read server version", env)
		}
		want := fmt.Sprintf("/postgresql%d/pg_dump", major)
		if _, err := os.Stat(pgLibexec + want); err != nil {
			t.Skipf("no client for PostgreSQL %d installed", major)
		}
		if cmd := pgCommand("pg_dump", conn, "--schema-only"); !strings.HasSuffix(cmd.Path, want) {
			t.Errorf("%s (PostgreSQL %d): ran %s, want ...%s", env, major, cmd.Path, want)
		} else if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: pg_dump failed: %v\n%s", env, err, out)
		}
	}
}
