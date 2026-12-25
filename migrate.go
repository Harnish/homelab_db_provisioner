package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"time"
)

// allDatabasesMigrated reports whether every database entry on the server has a
// completed migration (so the server no longer needs provisioning or backups).
func allDatabasesMigrated(server DatabaseServer) bool {
	if len(server.Databases) == 0 {
		return false
	}
	for _, db := range server.Databases {
		if db.Migrate == nil || !db.Migrate.Completed {
			return false
		}
	}
	return true
}

func resolveTargetServer(config *Config, targetName, sourceName string) (DatabaseServer, error) {
	if targetName == sourceName {
		return DatabaseServer{}, fmt.Errorf("target server must differ from source")
	}
	for _, s := range config.Servers {
		if s.Name != targetName {
			continue
		}
		if t, ok := serverDBType(s); !ok || t != PostgreSQL {
			return DatabaseServer{}, fmt.Errorf("target server %q is not PostgreSQL", targetName)
		}
		return s, nil
	}
	return DatabaseServer{}, fmt.Errorf("target server %q not found", targetName)
}

// persistMigrate records m on the named database. The entry is looked up by
// name, not index: a migration can run for minutes, and the admin UI may have
// added or removed entries meanwhile.
func persistMigrate(configPath, serverName, database string, m MigrateConfig) {
	configMu.Lock()
	defer configMu.Unlock()

	cfg, err := loadConfigFile(configPath)
	if err != nil {
		log.Printf("migrate: persist read %s: %v", configPath, err)
		return
	}
	for si := range cfg.Servers {
		if cfg.Servers[si].Name != serverName {
			continue
		}
		for di := range cfg.Servers[si].Databases {
			d := &cfg.Servers[si].Databases[di]
			if d.Database != database {
				continue
			}
			if d.Migrate != nil && *d.Migrate == m {
				return // unchanged; a write would only wake the watch loop
			}
			mc := m
			d.Migrate = &mc
			if m.Completed && m.Error == "" {
				relocateMigrated(cfg, si, di)
			}
			if err := saveConfigFile(configPath, cfg); err != nil {
				log.Printf("migrate: persist write: %v", err)
			}
			return
		}
	}
	log.Printf("migrate: %s/%s no longer in config, result not recorded", serverName, database)
}

// migrationFollowUp tells the operator what the app needs after db moves to
// target. Only a provisioner-managed Secret that carries connection_string is
// repointed by the provisioner (on its next pass); anything else, including a
// Secret holding just the password, has to be changed by hand. Either way,
// running pods keep the old values until they restart.
func migrationFollowUp(db DatabaseConfig, target, host string) string {
	where := "the new server"
	if target != "" {
		where = target
		if host != "" {
			where += " (" + host + ")"
		}
	}
	secret := db.K8sSecret
	if secret == "" {
		secret = db.MirrorSecret
	}
	switch {
	case secret != "" && secretsManager != nil && db.RequiresConnectString:
		return fmt.Sprintf("Kubernetes Secret %s gets the new connection_string, pointing at %s, on the provisioner's next pass. Restart the pods that use it so they pick it up.", secret, where)
	case secret != "" && secretsManager != nil:
		return fmt.Sprintf("Kubernetes Secret %s holds only the password, which doesn't change. Manual step: point the app's database host at %s, then restart its pods.", secret, where)
	default:
		return fmt.Sprintf("Manual step: %s doesn't use a provisioner-managed Kubernetes Secret, so nothing repoints the app. Change its connection settings to %s (same user and password) and restart it.", db.Database, where)
	}
}

// serverHost returns host:port from a connection string, or "" if it has none.
func serverHost(connStr string) string {
	u, err := url.Parse(connStr)
	if err != nil {
		return ""
	}
	return u.Host
}

// relocateMigrated moves a successfully migrated entry onto its target server,
// so the target lists it and provisions and backs it up from now on. If the
// target already has an entry by that name, or is gone, the completed entry
// stays on the source as a tombstone for the operator.
func relocateMigrated(cfg *Config, si, di int) {
	src := &cfg.Servers[si]
	d := src.Databases[di]
	for ti := range cfg.Servers {
		t := &cfg.Servers[ti]
		if t.Name != d.Migrate.TargetServer || ti == si {
			continue
		}
		for _, e := range t.Databases {
			if e.Database == d.Database {
				log.Printf("migrate: %s already lists %s; leaving the completed entry on %s", t.Name, d.Database, src.Name)
				return
			}
		}
		log.Printf("migrate: moved %s from %s to %s in the config", d.Database, src.Name, t.Name)
		d.MigratedFrom = &MigratedFrom{Server: src.Name, At: d.Migrate.CompletedAt}
		d.Migrate = nil
		t.Databases = append(t.Databases, d)
		src.Databases = append(src.Databases[:di], src.Databases[di+1:]...)
		return
	}
}

func runMigration(config *Config, serverIdx int, source DatabaseServer, dbIdx int, db DatabaseConfig, configPath string) {
	m := *db.Migrate
	var target DatabaseServer
	targetCreated := false
	fail := func(format string, args ...interface{}) {
		m.Completed = false
		m.Error = fmt.Sprintf(format, args...)
		log.Printf("migrate: %s/%s: %s", source.Name, db.Database, m.Error)
		// Remove the half-filled copy this run created, so a retry doesn't
		// stop at "target database already exists".
		if targetCreated {
			if err := dropPostgreSQLDatabase(target.RootConnectionString, db.Database); err != nil {
				log.Printf("migrate: %s/%s: could not remove incomplete copy on %s: %v", source.Name, db.Database, target.Name, err)
				m.Error += fmt.Sprintf(" (the incomplete copy on %s could not be removed; drop it before retrying: %v)", target.Name, err)
			}
		}
		persistMigrate(configPath, source.Name, db.Database, m)
	}

	target, err := resolveTargetServer(config, m.TargetServer, source.Name)
	if err != nil {
		fail("%v", err)
		return
	}
	log.Printf("migrate: %s/%s -> %s starting", source.Name, db.Database, target.Name)

	// The role on the target gets the live password, which may be in a
	// Kubernetes Secret rather than the config file.
	k8sCtx, k8sCancel := context.WithTimeout(context.Background(), 10*time.Second)
	db, err = applyK8sPassword(k8sCtx, source.RootConnectionString, db)
	k8sCancel()
	if err != nil {
		fail("read password from Kubernetes Secret: %v", err)
		return
	}

	// Prepare target.
	targetRoot, err := sql.Open("postgres", target.RootConnectionString)
	if err != nil {
		fail("open target: %v", err)
		return
	}
	exists, err := checkPostgreSQLDatabaseExists(context.Background(), targetRoot, db.Database)
	if err != nil {
		targetRoot.Close()
		fail("check target database: %v", err)
		return
	}
	if exists {
		targetRoot.Close()
		fail("target database %q already exists on %q, refusing to overwrite", db.Database, target.Name)
		return
	}
	targetCreated, err = provisionPostgreSQL(targetRoot, target.RootConnectionString, db, false)
	targetRoot.Close()
	if err != nil {
		fail("provision target: %v", err)
		return
	}

	// Dump + restore.
	fromBackup := false
	if dumpErr := migratePostgreSQLData(source.RootConnectionString, target.RootConnectionString, db.Database); dumpErr != nil {
		var de *pgDumpError
		if !m.LiveOnly && errors.As(dumpErr, &de) && isConnectionError(de.stderr) {
			log.Printf("migrate: %s/%s: source unreachable, falling back to newest backup", source.Name, db.Database)
			backupFile := findNewestBackup(config, configPath, source.Name, db.Database, PostgreSQL)
			if backupFile == "" {
				fail("source unreachable and no backup found")
				return
			}
			if err := restorePostgreSQL(target.RootConnectionString, db.Database, backupFile, config.BackupEncryptionKey); err != nil {
				fail("restore from backup %s: %v", backupFile, err)
				return
			}
			fromBackup = true
		} else {
			fail("%v", dumpErr)
			return
		}
	}

	// Verify.
	if fromBackup {
		if err := verifyTargetNonEmpty(target.RootConnectionString, db.Database); err != nil {
			fail("verification (backup fallback) failed: %v", err)
			return
		}
		log.Printf("migrate: %s/%s: restored from backup; full source/target verification skipped", source.Name, db.Database)
	} else {
		if err := verifyMigration(source.RootConnectionString, target.RootConnectionString, db.Database); err != nil {
			fail("verification failed: %v", err)
			return
		}
	}

	// A dump carries no planner statistics; without them the first queries on
	// the new server can be very slow. Autovacuum would catch up eventually.
	if err := analyzePostgreSQL(target.RootConnectionString, db.Database); err != nil {
		log.Printf("migrate: %s/%s: ANALYZE failed (non-fatal): %v", source.Name, db.Database, err)
	}

	// Success.
	m.Completed = true
	m.CompletedAt = time.Now().UTC().Format(time.RFC3339)
	m.Error = ""

	if m.ConfirmDrop {
		if err := dropPostgreSQLDatabase(source.RootConnectionString, db.Database); err != nil {
			m.Error = fmt.Sprintf("migration succeeded but source drop failed: %v", err)
			log.Printf("migrate: %s/%s: %s", source.Name, db.Database, m.Error)
		} else {
			log.Printf("migrate: %s/%s: dropped source database", source.Name, db.Database)
		}
	}

	persistMigrate(configPath, source.Name, db.Database, m)
	log.Printf("migrate: %s/%s -> %s complete. %s", source.Name, db.Database, target.Name,
		migrationFollowUp(db, target.Name, serverHost(target.RootConnectionString)))
}

type pgDumpError struct {
	err    error
	stderr string
}

func (e *pgDumpError) Error() string { return fmt.Sprintf("pg_dump: %v: %s", e.err, e.stderr) }
func (e *pgDumpError) Unwrap() error { return e.err }

// migratePostgreSQLData streams pg_dump (source) directly into psql (target).
// A pg_dump failure is returned as *pgDumpError. Any restore error is returned
// too: the row-count check can't see a missing index, constraint or grant, and
// the source may be dropped after a success.
func migratePostgreSQLData(sourceConnStr, targetConnStr, database string) error {
	src, err := connStrWithDB(sourceConnStr, database)
	if err != nil {
		return err
	}
	tgt, err := connStrWithDB(targetConnStr, database)
	if err != nil {
		return err
	}

	dump := pgCommand("pg_dump", src)
	restore := pgCommand("psql", tgt, "--set", "ON_ERROR_STOP=0")

	pipe, err := dump.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	restore.Stdin = pipe

	var dumpErr, restoreErr strings.Builder
	dump.Stderr = &dumpErr
	restore.Stderr = &restoreErr

	if err := restore.Start(); err != nil {
		return fmt.Errorf("start psql: %w", err)
	}
	if err := dump.Run(); err != nil {
		if restore.Process != nil {
			_ = restore.Process.Kill()
		}
		_ = restore.Wait()
		return &pgDumpError{err: err, stderr: dumpErr.String()}
	}
	err = restore.Wait()
	// psql exits 0 after failed statements, so look at what it printed as well.
	first, count := firstPSQLError(restoreErr.String())
	if err == nil && count == 0 {
		return nil
	}
	log.Printf("migrate: psql errors restoring %s: %v: %s", database, err, restoreErr.String())
	if count == 0 {
		return fmt.Errorf("restore: psql: %w", err)
	}
	return fmt.Errorf("restore: %d statement(s) failed, all listed in the log; first: %s", count, first)
}

// firstPSQLError returns the first ERROR line in psql's stderr and how many
// there are.
func firstPSQLError(stderr string) (first string, count int) {
	for _, line := range strings.Split(stderr, "\n") {
		if strings.Contains(line, "ERROR:") {
			if count == 0 {
				first = strings.TrimSpace(line)
			}
			count++
		}
	}
	return first, count
}

func analyzePostgreSQL(rootConnStr, database string) error {
	connStr, err := connStrWithDB(rootConnStr, database)
	if err != nil {
		return err
	}
	conn, err := sql.Open("postgres", connStr)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.ExecContext(context.Background(), "ANALYZE")
	return err
}

func dropPostgreSQLDatabase(rootConnStr, database string) error {
	conn, err := sql.Open("postgres", rootConnStr)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer conn.Close()
	stmt := fmt.Sprintf("DROP DATABASE %s WITH (FORCE)", quoteIdentifier(database))
	if _, err := conn.ExecContext(context.Background(), stmt); err != nil {
		return fmt.Errorf("drop database: %w", err)
	}
	return nil
}

const baseTableQuery = `
SELECT table_schema, table_name
FROM information_schema.tables
WHERE table_type = 'BASE TABLE'
  AND table_schema NOT IN ('pg_catalog', 'information_schema')
ORDER BY 1, 2`

// ponytail: O(tables) exact count() queries, full scan each. Fine for homelab DB
// sizes; swap to pg_class.reltuples estimates if this gets slow.
func queryTableCounts(connStr string) (map[string]int64, error) {
	conn, err := sql.Open("postgres", connStr)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	defer conn.Close()
	ctx := context.Background()

	rows, err := conn.QueryContext(ctx, baseTableQuery)
	if err != nil {
		return nil, fmt.Errorf("list tables: %w", err)
	}
	type tbl struct{ schema, name string }
	var tables []tbl
	for rows.Next() {
		var s, n string
		if err := rows.Scan(&s, &n); err != nil {
			rows.Close()
			return nil, err
		}
		tables = append(tables, tbl{s, n})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	counts := make(map[string]int64, len(tables))
	for _, tb := range tables {
		q := fmt.Sprintf("SELECT count(*) FROM %s.%s", quoteIdentifier(tb.schema), quoteIdentifier(tb.name))
		var c int64
		if err := conn.QueryRowContext(ctx, q).Scan(&c); err != nil {
			return nil, fmt.Errorf("count %s.%s: %w", tb.schema, tb.name, err)
		}
		counts[tb.schema+"."+tb.name] = c
	}
	return counts, nil
}

func verifyMigration(sourceConnStr, targetConnStr, database string) error {
	src, err := connStrWithDB(sourceConnStr, database)
	if err != nil {
		return err
	}
	tgt, err := connStrWithDB(targetConnStr, database)
	if err != nil {
		return err
	}
	sourceCounts, err := queryTableCounts(src)
	if err != nil {
		return fmt.Errorf("read source counts: %w", err)
	}
	targetCounts, err := queryTableCounts(tgt)
	if err != nil {
		return fmt.Errorf("read target counts: %w", err)
	}
	return compareTableCounts(sourceCounts, targetCounts)
}

func verifyTargetNonEmpty(targetConnStr, database string) error {
	tgt, err := connStrWithDB(targetConnStr, database)
	if err != nil {
		return err
	}
	counts, err := queryTableCounts(tgt)
	if err != nil {
		return fmt.Errorf("read target counts: %w", err)
	}
	if len(counts) == 0 {
		return fmt.Errorf("target database %q has no tables after restore", database)
	}
	return nil
}

var connErrMarkers = []string{
	"could not connect",
	"connection refused",
	"could not translate host name",
	"no such host",
	"connection timed out",
}

func isConnectionError(stderr string) bool {
	low := strings.ToLower(stderr)
	for _, m := range connErrMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

// compareTableCounts returns nil only if both maps have identical keys and values.
func compareTableCounts(source, target map[string]int64) error {
	keys := make([]string, 0, len(source))
	for k := range source {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		tv, ok := target[k]
		if !ok {
			return fmt.Errorf("table %s present on source but missing on target", k)
		}
		if tv != source[k] {
			return fmt.Errorf("table %s row count mismatch: source=%d target=%d", k, source[k], tv)
		}
	}
	extra := make([]string, 0)
	for k := range target {
		if _, ok := source[k]; !ok {
			extra = append(extra, k)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		return fmt.Errorf("tables present on target but missing on source: %s", strings.Join(extra, ", "))
	}
	return nil
}
