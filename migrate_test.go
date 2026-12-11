package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTempConfig(t *testing.T, cfg Config) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, out, 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func readConfig(t *testing.T, path string) Config {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPersistMigrate_WritesBlock(t *testing.T) {
	cfg := Config{Servers: []DatabaseServer{{
		Name: "old-pg", RootConnectionString: "postgres://r:p@old/postgres",
		Databases: []DatabaseConfig{{Database: "app", User: "app", Password: "pw"}},
	}}}
	path := writeTempConfig(t, cfg)

	persistMigrate(path, "old-pg", "app", MigrateConfig{TargetServer: "new-pg", Error: "boom"})

	got := readConfig(t, path).Servers[0].Databases[0].Migrate
	if got == nil || got.TargetServer != "new-pg" || got.Error != "boom" {
		t.Fatalf("unexpected: %+v", got)
	}
}

func TestPersistMigrate_UnknownEntryIsNoop(t *testing.T) {
	cfg := Config{Servers: []DatabaseServer{{Name: "s", Databases: []DatabaseConfig{{Database: "d"}}}}}
	path := writeTempConfig(t, cfg)
	persistMigrate(path, "gone", "d", MigrateConfig{TargetServer: "x"}) // must not panic
	if readConfig(t, path).Servers[0].Databases[0].Migrate != nil {
		t.Error("expected no change")
	}
}

func TestRunMigration_UnknownTargetRecordsError(t *testing.T) {
	cfg := Config{Servers: []DatabaseServer{{
		Name: "old-pg", RootConnectionString: "postgres://r:p@old/postgres",
		Databases: []DatabaseConfig{{
			Database: "app", User: "app", Password: "pw",
			Migrate: &MigrateConfig{TargetServer: "ghost"},
		}},
	}}}
	path := writeTempConfig(t, cfg)

	runMigration(&cfg, 0, cfg.Servers[0], 0, cfg.Servers[0].Databases[0], path)

	got := readConfig(t, path).Servers[0].Databases[0].Migrate
	if got == nil || got.Completed || !strings.Contains(got.Error, "not found") {
		t.Fatalf("expected not-found error recorded, got %+v", got)
	}
}

func testConfig2PG() *Config {
	return &Config{Servers: []DatabaseServer{
		{Name: "old-pg", RootConnectionString: "postgres://r:p@old:5432/postgres"},
		{Name: "new-pg", RootConnectionString: "postgres://r:p@new:5432/postgres"},
		{Name: "maria", RootConnectionString: "mariadb://r:p@m:3306/mysql"},
	}}
}

func TestAllDatabasesMigrated(t *testing.T) {
	done := &MigrateConfig{TargetServer: "x", Completed: true}
	cases := []struct {
		name string
		srv  DatabaseServer
		want bool
	}{
		{"empty", DatabaseServer{}, false},
		{"one pending", DatabaseServer{Databases: []DatabaseConfig{{Migrate: &MigrateConfig{TargetServer: "x"}}}}, false},
		{"mixed", DatabaseServer{Databases: []DatabaseConfig{{Migrate: done}, {}}}, false},
		{"all done", DatabaseServer{Databases: []DatabaseConfig{{Migrate: done}, {Migrate: done}}}, true},
	}
	for _, c := range cases {
		if got := allDatabasesMigrated(c.srv); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestResolveTargetServer_OK(t *testing.T) {
	s, err := resolveTargetServer(testConfig2PG(), "new-pg", "old-pg")
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if s.Name != "new-pg" {
		t.Errorf("got %q", s.Name)
	}
}

func TestResolveTargetServer_NotFound(t *testing.T) {
	if _, err := resolveTargetServer(testConfig2PG(), "ghost", "old-pg"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("want not-found error, got %v", err)
	}
}

func TestResolveTargetServer_NotPostgreSQL(t *testing.T) {
	if _, err := resolveTargetServer(testConfig2PG(), "maria", "old-pg"); err == nil || !strings.Contains(err.Error(), "not PostgreSQL") {
		t.Fatalf("want not-PostgreSQL error, got %v", err)
	}
}

func TestResolveTargetServer_SameAsSource(t *testing.T) {
	if _, err := resolveTargetServer(testConfig2PG(), "old-pg", "old-pg"); err == nil || !strings.Contains(err.Error(), "differ") {
		t.Fatalf("want differ error, got %v", err)
	}
}

func TestIsConnectionError(t *testing.T) {
	for _, s := range []string{
		"pg_dump: error: connection to server failed: could not connect to server",
		"could not translate host name \"old\" to address",
		"dial tcp: connection refused",
	} {
		if !isConnectionError(s) {
			t.Errorf("expected connection error for %q", s)
		}
	}
	if isConnectionError("pg_dump: error: permission denied for table foo") {
		t.Error("permission error misclassified as connection error")
	}
}

func TestPgDumpError_Unwrap(t *testing.T) {
	inner := fmt.Errorf("exit status 1")
	e := &pgDumpError{err: inner, stderr: "could not connect"}
	if !strings.Contains(e.Error(), "could not connect") {
		t.Errorf("Error() = %q", e.Error())
	}
	if !errors.Is(e, inner) {
		t.Error("expected Unwrap to expose inner error")
	}
}

func TestCompareTableCounts_Equal(t *testing.T) {
	a := map[string]int64{"public.users": 10, "public.orders": 3}
	b := map[string]int64{"public.orders": 3, "public.users": 10}
	if err := compareTableCounts(a, b); err != nil {
		t.Fatalf("expected equal, got %v", err)
	}
}

func TestCompareTableCounts_MissingTable(t *testing.T) {
	a := map[string]int64{"public.users": 10, "public.orders": 3}
	b := map[string]int64{"public.users": 10}
	if err := compareTableCounts(a, b); err == nil || !strings.Contains(err.Error(), "orders") {
		t.Fatalf("want missing-table error, got %v", err)
	}
}

func TestCompareTableCounts_CountMismatch(t *testing.T) {
	a := map[string]int64{"public.users": 10}
	b := map[string]int64{"public.users": 9}
	if err := compareTableCounts(a, b); err == nil || !strings.Contains(err.Error(), "users") {
		t.Fatalf("want count-mismatch error, got %v", err)
	}
}

func TestPersistMigrate_UnchangedSkipsWrite(t *testing.T) {
	m := MigrateConfig{TargetServer: "new-pg", Error: "boom"}
	cfg := Config{Servers: []DatabaseServer{{
		Name: "old-pg", RootConnectionString: "postgres://r:p@old/postgres",
		Databases: []DatabaseConfig{{Database: "app", User: "app", Migrate: &m}},
	}}}
	path := writeTempConfig(t, cfg)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}

	persistMigrate(path, "old-pg", "app", m)

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(old) {
		t.Error("unchanged migrate block rewrote the config; that wakes the watch loop")
	}
}

// A failed migration must wait for the operator. Retrying it on every pass
// loops forever, because recording the failure rewrites the config file.
func TestProcessConfig_FailedMigrationIsNotRetried(t *testing.T) {
	cfg := Config{Servers: []DatabaseServer{{
		Name: "old-pg", RootConnectionString: "postgres://r:p@old/postgres",
		Databases: []DatabaseConfig{{
			Database: "app", User: "app", Password: "pw",
			Migrate: &MigrateConfig{TargetServer: "ghost", Error: "original cause"},
		}},
	}}}
	path := writeTempConfig(t, cfg)
	t.Setenv("CONFIG_PATH", path)

	migrationPass(&cfg)

	// Had it run, the unknown target would have replaced the error.
	got := readConfig(t, path).Servers[0].Databases[0].Migrate
	if got == nil || got.Error != "original cause" {
		t.Fatalf("failed migration was retried and its error replaced: %+v", got)
	}
}

func TestPersistMigrate_CompletedMovesEntryToTarget(t *testing.T) {
	cfg := Config{Servers: []DatabaseServer{
		{Name: "old-pg", RootConnectionString: "postgres://r:p@old/postgres", Databases: []DatabaseConfig{
			{Database: "keep", User: "keep"},
			{Database: "app", User: "app", Migrate: &MigrateConfig{TargetServer: "new-pg"}},
		}},
		{Name: "new-pg", RootConnectionString: "postgres://r:p@new/postgres"},
	}}
	path := writeTempConfig(t, cfg)

	persistMigrate(path, "old-pg", "app", MigrateConfig{TargetServer: "new-pg", Completed: true, CompletedAt: "now"})

	got := readConfig(t, path)
	if src := got.Servers[0].Databases; len(src) != 1 || src[0].Database != "keep" {
		t.Errorf("source databases = %+v, want only keep", src)
	}
	tgt := got.Servers[1].Databases
	if len(tgt) != 1 || tgt[0].Database != "app" || tgt[0].User != "app" || tgt[0].Migrate != nil {
		t.Errorf("target databases = %+v, want app without a migrate block", tgt)
	}
	if mf := tgt[0].MigratedFrom; mf == nil || *mf != (MigratedFrom{Server: "old-pg", At: "now"}) {
		t.Errorf("migrated_from = %+v, want old-pg at now", mf)
	}
}

func TestPersistMigrate_CompletedStaysWhenTargetHasEntryOrErrored(t *testing.T) {
	for name, tc := range map[string]struct {
		target []DatabaseConfig
		errMsg string
	}{
		"target already lists it": {target: []DatabaseConfig{{Database: "app", User: "other"}}},
		"source drop failed":      {errMsg: "migration succeeded but source drop failed: x"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := Config{Servers: []DatabaseServer{
				{Name: "old-pg", RootConnectionString: "postgres://r:p@old/postgres", Databases: []DatabaseConfig{
					{Database: "app", User: "app", Migrate: &MigrateConfig{TargetServer: "new-pg"}},
				}},
				{Name: "new-pg", RootConnectionString: "postgres://r:p@new/postgres", Databases: tc.target},
			}}
			path := writeTempConfig(t, cfg)

			persistMigrate(path, "old-pg", "app", MigrateConfig{TargetServer: "new-pg", Completed: true, Error: tc.errMsg})

			got := readConfig(t, path)
			if src := got.Servers[0].Databases; len(src) != 1 || src[0].Migrate == nil || !src[0].Migrate.Completed {
				t.Errorf("source databases = %+v, want the completed tombstone kept", src)
			}
			if len(got.Servers[1].Databases) != len(tc.target) {
				t.Errorf("target databases = %+v, want unchanged", got.Servers[1].Databases)
			}
		})
	}
}

// An inactive server is listed but never touched: no connection, no deploy,
// no migration onto it, and it doesn't count as unreachable.
func TestProcessConfig_InactiveServerIsSkipped(t *testing.T) {
	off := false
	cfg := Config{Servers: []DatabaseServer{
		{Name: "old-pg", Active: &off, RootConnectionString: "", Deploy: &DeployConfig{Name: "pg20", Image: "postgres:20"}},
		{Name: "src", RootConnectionString: "postgres://r:p@127.0.0.1:1/postgres", Databases: []DatabaseConfig{{
			Database: "app", User: "app", Password: "pw",
			Migrate: &MigrateConfig{TargetServer: "old-pg"},
		}}},
	}}
	path := writeTempConfig(t, cfg)
	t.Setenv("CONFIG_PATH", path)

	migrationPass(&cfg)
	deployPass(&cfg)

	got := readConfig(t, path)
	if m := got.Servers[1].Databases[0].Migrate; m == nil || m.Error != "" || m.Completed {
		t.Errorf("migration onto an inactive server ran: %+v", m)
	}
	if got.Servers[0].RootConnectionString != "" {
		t.Error("inactive server was deployed")
	}

	cfg.Servers = cfg.Servers[:1]
	if err := processConfig(&cfg); err != nil {
		t.Errorf("inactive server counted as a failure: %v", err)
	}
}

func TestMigrationFollowUp(t *testing.T) {
	db := DatabaseConfig{Database: "app"}
	if got := migrationFollowUp(db, "pg19", "pg19.default.svc:5432"); !strings.Contains(got, "Manual step") || !strings.Contains(got, "pg19 (pg19.default.svc:5432)") {
		t.Errorf("no secret: %q", got)
	}
	// A Secret only counts when Secrets mode is on.
	db.K8sSecret, db.RequiresConnectString = "app-credentials", true
	if got := migrationFollowUp(db, "pg19", ""); !strings.Contains(got, "Manual step") {
		t.Errorf("secret without Secrets mode: %q", got)
	}

	secretsManager = &k8sSecretsManager{namespace: "default"}
	defer func() { secretsManager = nil }()
	if got := migrationFollowUp(db, "pg19", ""); !strings.Contains(got, "Restart the pods") || strings.Contains(got, "Manual") {
		t.Errorf("secret with connection_string: %q", got)
	}
	db.RequiresConnectString = false
	if got := migrationFollowUp(db, "pg19", ""); !strings.Contains(got, "Manual step") || !strings.Contains(got, "only the password") {
		t.Errorf("password-only secret: %q", got)
	}
	db.K8sSecret, db.MirrorSecret, db.RequiresConnectString = "", "app-mirror", true
	if got := migrationFollowUp(db, "pg19", ""); !strings.Contains(got, "app-mirror") || !strings.Contains(got, "Restart the pods") {
		t.Errorf("mirror secret: %q", got)
	}
}

// A deploy server without a connection string yet is typed by its image: a
// MariaDB one isn't a Postgres migration target, and a Postgres one makes the
// migration wait until it is deployed rather than fail.
func TestMigration_UndeployedTarget(t *testing.T) {
	cfg := Config{Servers: []DatabaseServer{
		{Name: "src", RootConnectionString: "postgres://r:p@127.0.0.1:1/postgres", Databases: []DatabaseConfig{{
			Database: "app", User: "app", Password: "pw", Migrate: &MigrateConfig{TargetServer: "pg-new"},
		}}},
		{Name: "pg-new", Deploy: &DeployConfig{Name: "pgnew", Image: "postgres:19"}},
		{Name: "maria-new", Deploy: &DeployConfig{Name: "marianew", Image: "mariadb:11"}},
	}}
	if _, err := resolveTargetServer(&cfg, "maria-new", "src"); err == nil || !strings.Contains(err.Error(), "not PostgreSQL") {
		t.Errorf("undeployed MariaDB target: err=%v, want not PostgreSQL", err)
	}
	if _, err := resolveTargetServer(&cfg, "pg-new", "src"); err != nil {
		t.Errorf("undeployed Postgres target: %v", err)
	}

	path := writeTempConfig(t, cfg)
	t.Setenv("CONFIG_PATH", path)
	migrationPass(&cfg)
	if m := readConfig(t, path).Servers[0].Databases[0].Migrate; m == nil || m.Error != "" || m.Completed {
		t.Errorf("migration onto an undeployed server should wait, got %+v", m)
	}
}
