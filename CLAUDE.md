# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Commands

```bash
# Run all tests
go test ./...

# Run a single test
go test -run TestUpdatePassword_Success ./...

# Run integration tests (need MIGRATE_SOURCE_CONN / MIGRATE_TARGET_CONN /
# TEST_MARIADB_CONN / TEST_MONGO_CONN; each test skips if its variable is unset)
go test -tags integration ./...

# Build the binary
go build -o provisioner .

# Run locally (one-shot)
CONFIG_PATH=./config.json go run .

# Run locally (watch mode)
WATCH_MODE=true CONFIG_PATH=./config.json go run .

# Run with admin UI
ADMIN_SITE=true ADMIN_USER=admin ADMIN_PASSWORD=secret WATCH_MODE=true CONFIG_PATH=./config.json go run .

# Docker Compose (starts postgres + postgres-target + mariadb + provisioner using config-multi.json)
docker-compose up --build
```

## Architecture

The entire application lives in four Go files in the package root (`package main`):

- **`main.go`** — config types, DB provisioning logic, watch loop
- **`admin.go`** — optional HTTP admin UI (view/add databases, change passwords)
- **`backup.go`** — backup scheduler, pg_dump/mysqldump execution, retention pruning
- **`mongo.go`** — MongoDB provisioning, mongodump/mongorestore, backup scheduling

### Data flow

1. `main()` reads `CONFIG_PATH` and optionally starts the admin server in a goroutine.
2. In one-shot mode, `loadConfig()` → `processConfig()` runs once and exits.
3. In watch mode, a polling loop (`runWatchMode`) checks the config file's mtime every 10 seconds and re-runs `processConfig()` on change. If a server was unreachable (`errServerUnreachable`), it also re-runs after 60 seconds without waiting for a change.
4. `processConfig()` iterates over `Config.Servers`, detects DB type from the connection string prefix (`postgres://` vs `mariadb://`/`mysql://`), converts MariaDB URLs to the go-sql-driver DSN format, then calls `provisionPostgreSQL` or `provisionMariaDB` per database entry.

### Concurrency

`configMu` (a `sync.RWMutex` in `main.go`) guards all config file reads/writes. The admin HTTP handlers hold the write lock when modifying the config file; the watch loop and provisioner hold the read lock. This prevents races between the admin UI and the watch loop.

### Admin UI

`admin.go` exposes three HTTP endpoints behind HTTP Basic Auth:
- `GET /` — renders the inline Go template with the current config state
- `POST /update-password` — updates a password by `server_index`/`db_index`, writes config to disk
- `POST /add-database` — appends a new `DatabaseConfig` to a server, writes config to disk

Config writes use `json.MarshalIndent` and `os.WriteFile` with `0600` permissions. The admin UI is most useful with `WATCH_MODE=true` since the provisioner auto-picks up the written changes.

### Input validation and quoting

`validateDatabaseConfig` (`main.go`) is the single gate for database/user names, permissions and extensions. The three `provision*` functions call it, and so do the API and admin handlers (via `checkDatabase` in `api.go`). Names also become backup directory names, so it rejects path separators. Use `quoteIdentifier`/`pq.QuoteLiteral` for PostgreSQL and `mysqlIdentifier`/`mysqlLiteral` for MariaDB; never interpolate a name or password into SQL directly, and never log a statement that contains a password (use `redactedLiteral`).

All config writes go through `saveConfigFile` (`api.go`), which writes a temp file and renames it. `pg_dump`/`psql` are built with `pgCommand` and the Mongo tools with `runMongoTool`, which keep passwords out of process arguments.

### Deploying servers

`deploy.go`: a `deploy` block on a `DatabaseServer` (`name`, `image`, optional `password`, `storage`, `data_path`) makes `deployPass` (top of `processConfig`, before `migrationPass`) create any missing Secret `<name>-root`, hostPath PV `<namespace>-<name>` (only with `data_path`, which `checkDataPath` keeps under `DEPLOY_DATA_ROOT`; pre-bound via `claimRef`, empty storage class), PVC, Deployment and Service via `ensureDeployed`, then write the derived `root_connection_string` back to the config (`persistRootConnString`) so every other consumer works unchanged. DB type and admin user come from the image name (`imageSpecFor`). Existing objects are never updated; unlabelled ones are refused. The client is `secretsManager` if set, else a lazily built in-cluster one (`deployKube`) so deploys don't switch on Secrets mode. A server whose connection string is still empty is skipped and counted unreachable; everything else that needs its type uses `serverDBType` (image-derived until deployed), and a migration onto it waits. `checkDeploy` limits images to Docker Hub official ones plus `DEPLOY_ALLOWED_IMAGES` (`checkDeployImage`). `checkDeployReuse` (in `ensureDeployed`, and up front via `checkDeployName` in the UI/API) refuses a deploy name whose leftover Deployment runs another DB type. `config-deploy.json` is the documented example (one server per DB type); `TestConfigDeployExample` keeps it valid.

### DB type detection

`detectDBType` inspects the connection string prefix. MariaDB/MySQL URLs are reformatted from `mariadb://user:pass@host:port/db` to the `go-sql-driver/mysql` DSN `user:pass@tcp(host:port)/db` by `mariaDBDSN` (`backup.go`).

### Backup scheduler

`startBackupScheduler` (called as a goroutine from `main`) waits two minutes, runs a catch-up pass (`runBackups` with `catchUp=true`: only backups whose newest local file is older than their schedule, decided by `backupDue`), then sleeps until each midnight and calls `runBackups`. It reads the live config (under `configMu.RLock`) on each tick so config changes are picked up without a restart.

`provisionPostgreSQL` and `provisionMariaDB` now return `(bool, error)` where the bool signals that the database was **newly created** (did not previously exist). `processConfig` uses this to gate the optional restore: if `created && !dryRun && backup.restore_on_create`, it calls `restoreDatabase`, which calls `findNewestBackup` (globs `backups/{server-slug}/{database}/{database}_*.sql.gz`, sorts alphabetically, returns the last entry) and pipes the decompressed file into `psql` or `mysql`. `MariaDB` added `checkMariaDBDatabaseExists` to support the created-flag logic.

`runBackups` iterates all servers/databases with `backup.enabled: true`. Daily backups run every midnight; weekly backups run only when `time.Now().Weekday() == time.Sunday`. It calls `backupPostgreSQL` (which rewrites the connection string path to the target DB and shells out to `pg_dump`) or `backupMariaDB` (shells out to `mysqldump` with `MYSQL_PWD` set in the subprocess env). Output is gzip-compressed directly from the command's stdout into `{config_dir}/backups/{server-slug}/{database}/{database}_{YYYY-MM-DD}.sql.gz`. After a successful backup, `pruneBackups` sorts the glob matches alphabetically (date-prefixed names sort chronologically) and deletes the oldest files beyond `keep_count`.

The Dockerfile final stage uses `alpine:3.25` (instead of distroless) to provide `pg_dump`/`psql` (`postgresql18-client` and `postgresql19-client`, installed side by side under `/usr/libexec/postgresqlNN/`) and `mysqldump` (`mariadb-client`). `pgCommand` asks the server its major version (`serverMajor`) and runs that version's tool (`pgBinary`), falling back to the default on PATH; to support a new major, add its client package. `mongodump`/`mongorestore` come from `mongodb-tools`.

When `Config.S3` is set (top-level `s3` block: `bucket`, `region`, optional `endpoint` for MinIO/S3-compatible targets, optional `prefix`), every successful local backup is also uploaded to `s3://{bucket}/{prefix}/{server-slug}/{database}/{filename}` and pruned to the same `keep_count` as the local copy. S3 credentials come from the environment (`AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`/etc., the AWS SDK default chain) — never from `config.json`. If `restore_on_create` triggers a restore and no local backup file exists (e.g. a fresh container with an empty `backups/` volume), `findNewestBackup` falls back to downloading the newest object from S3. All S3 operations are logged and non-fatal; local backup/restore is unaffected if S3 is unreachable or unconfigured.

Backup encryption (`crypt.go`): with top-level `backup_encryption_key` set, `createBackup` streams dumps through `age` passphrase encryption and the file gets an extra `.age` suffix; `openBackup` decrypts by that suffix, so older plaintext backups still restore. All dump/restore functions go through these two, and all local listing through `backupFiles`. A key under 20 characters fails the backup, never writes plaintext.

### Dry-run mode

### Inactive servers

`DatabaseServer.Active` (`*bool`, `active`; unset = active, see `IsActive`) lets a server sit in the config and UI unused. `deployPass`, `migrationPass` (as source, and a migration onto an inactive target waits), the `processConfig` provisioning loop (not counted unreachable) and `runBackups` skip it. Writers store only `false` (`inactiveOnly`). The UI toggles it via `POST /set-server-active`; the API via `active` on create/PATCH.

Each `DatabaseServer` has an optional `dry_run: true` field. When set, all SQL statements are logged with `[DRY RUN]` prefix but not executed.

### Database migration (PostgreSQL only)

`migrate.go` owns database migration — moving a PostgreSQL database from one `DatabaseServer` to another, primarily for major-version upgrades.

A `migrate` block on a database entry (`target_server`, optional `confirm_drop`) is picked up by a dedicated pass at the top of `processConfig`, which runs *before* normal provisioning so the backup fallback works even when the source server is unreachable. `runMigration`:

1. Resolves `target_server` (must exist in `config.Servers` and be PostgreSQL; must differ from source).
2. Refuses if the target database already exists; otherwise `provisionPostgreSQL` creates the role/database/extensions/permissions on the target.
3. Streams `pg_dump` (source) → `psql` (target). If `pg_dump` cannot reach the source, falls back to `findNewestBackup` + `restorePostgreSQL`. Any `psql` error (it exits 0 after failed statements, so stderr is scanned for `ERROR:`) fails the migration and removes the copy; the backup fallback only logs restore errors.
4. Verifies by comparing per-base-table row counts source vs target (`verifyMigration`). The backup-fallback path only checks the target is non-empty (`verifyTargetNonEmpty`).
5. On success sets `migrate.completed` + `completed_at`. If `confirm_drop`, runs `DROP DATABASE ... WITH (FORCE)` on the source (the role is left intact).

Failures are recorded in `migrate.error` and are never fatal. A failed entry is not retried until the operator reschedules it (recording the failure rewrites the config, so retrying on every pass would loop), and a failure removes the target database that run created, so the retry starts clean. A completed entry becomes a tombstone: the `processConfig` provisioning loop, `runBackups`, and the Mongo backup scheduler all skip it, and `allDatabasesMigrated` short-circuits a server whose entries are all tombstones (no connection attempt). On a clean success `persistMigrate` then moves the entry onto the target server (`relocateMigrated`, `migrate` block replaced by `migrated_from`), so the target lists, provisions and backs it up; it stays as a tombstone only if the target already lists that name or the source drop failed, for the operator to remove or move. The admin UI writes/clears the `migrate` block via `POST /migrate-database`.

The app still points at the old server after a migration. `migrationFollowUp` (`migrate.go`) words what to do: with Secrets mode on and a `k8s_secret`/`mirror_secret` plus `requires_connect_string`, the provisioner rewrites `connection_string` on its next pass and the operator only restarts pods; anything else is a manual repoint. It is logged on completion, shown in the flash when scheduling, in the schedule form and pending panel, and on the moved entry while `migrated_from` is set (a health warning until the operator dismisses it with `dismiss_followup` on `POST /migrate-database`).

Verification limitation: only base-table row-count parity is checked; sequences, views, functions, and grants are restored by `pg_dump` but not independently verified.

Servers with an empty `databases` list are now valid (a migration target that databases will be moved onto) — `loadConfig` logs a notice instead of erroring.

The end-to-end path is covered by `migrate_integration_test.go` (`//go:build integration`), which needs two reachable Postgres instances via `MIGRATE_SOURCE_CONN` / `MIGRATE_TARGET_CONN`. `docker-compose.yaml` provides a `postgres-target` service (port 5433) for this.

## Key environment variables

| Variable | Default | Purpose |
|---|---|---|
| `CONFIG_PATH` | `/config/config.json` | Path to config file |
| `WATCH_MODE` | `false` | Poll config file for changes |
| `ADMIN_SITE` | — | `true` to enable admin HTTP server |
| `ADMIN_USER` / `ADMIN_PASSWORD` | — | Basic Auth credentials (required when `ADMIN_SITE=true`) |
| `ADMIN_PORT` | `8080` | Admin server port |
| `DEPLOY_DATA_ROOT` | — | Base directory for deploy `data_path` (hostPath PVs); unset = `data_path` refused |
| `DEPLOY_ALLOWED_IMAGES` | — | Extra image repositories deploys may use (`checkDeployImage`); default is Docker Hub official images only |
