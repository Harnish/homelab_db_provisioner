package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
)

var configMu sync.RWMutex

type BackupConfig struct {
	Enabled         bool   `json:"enabled"`
	Schedule        string `json:"schedule"` // "daily" or "weekly"
	KeepCount       int    `json:"keep_count"`
	RestoreOnCreate bool   `json:"restore_on_create"` // restore newest backup when db is newly created
}

type MigrateConfig struct {
	TargetServer string `json:"target_server"`          // Name of a DatabaseServer already present in config.Servers
	ConfirmDrop  bool   `json:"confirm_drop,omitempty"` // drop the database on the source server after a verified restore
	LiveOnly     bool   `json:"live_only,omitempty"`    // fail if the source is unreachable instead of restoring the newest backup
	Completed    bool   `json:"completed,omitempty"`    // set true by the provisioner on success
	CompletedAt  string `json:"completed_at,omitempty"` // RFC3339 timestamp, set on success
	Error        string `json:"error,omitempty"`        // last failure message; cleared on success
}

type S3Config struct {
	Bucket   string `json:"bucket"`
	Region   string `json:"region"`
	Endpoint string `json:"endpoint,omitempty"`
	Prefix   string `json:"prefix,omitempty"`
}

type DatabaseConfig struct {
	Database              string         `json:"database"`
	User                  string         `json:"user"`
	Password              string         `json:"password"`
	Permissions           []string       `json:"permissions"`
	Extensions            []string       `json:"extensions,omitempty"`
	Backup                *BackupConfig  `json:"backup,omitempty"`
	RequiresConnectString bool           `json:"requires_connect_string,omitempty"`
	K8sSecret             string         `json:"k8s_secret,omitempty"`    // name of the Kubernetes Secret holding the password; empty means Password is used
	MirrorSecret          string         `json:"mirror_secret,omitempty"` // transition aid: publish the config password to this Secret without making the Secret the source of truth
	Migrate               *MigrateConfig `json:"migrate,omitempty"`
	MigratedFrom          *MigratedFrom  `json:"migrated_from,omitempty"` // set when a migration moved this entry here; cleared when the operator confirms the app follow-up
}

// MigratedFrom records where a migrated entry came from, so the admin UI can
// remind the operator to repoint the app until they dismiss it.
type MigratedFrom struct {
	Server string `json:"server"`
	At     string `json:"at,omitempty"` // RFC3339
}

type DatabaseServer struct {
	Name                 string           `json:"name"`
	RootConnectionString string           `json:"root_connection_string"`
	DryRun               bool             `json:"dry_run"`
	Active               *bool            `json:"active,omitempty"` // false: listed but not deployed, provisioned, migrated or backed up; unset means active
	Deploy               *DeployConfig    `json:"deploy,omitempty"` // run the server in Kubernetes; root_connection_string is then filled in
	Databases            []DatabaseConfig `json:"databases"`
}

// IsActive reports whether the provisioner should act on s. A server is active
// unless the config says "active": false.
func (s DatabaseServer) IsActive() bool { return s.Active == nil || *s.Active }

type Config struct {
	Servers []DatabaseServer `json:"servers"`
	S3      *S3Config        `json:"s3,omitempty"`
	// BackupEncryptionKey, if set, is the passphrase new backups are encrypted with (crypt.go).
	BackupEncryptionKey string `json:"backup_encryption_key,omitempty"`
}

type DBType int

const (
	PostgreSQL DBType = iota
	MariaDB
	MongoDB
)

func detectDBType(connStr string) DBType {
	if strings.HasPrefix(connStr, "mongodb://") || strings.HasPrefix(connStr, "mongodb+srv://") {
		return MongoDB
	}
	if strings.HasPrefix(connStr, "mariadb://") || strings.HasPrefix(connStr, "mysql://") {
		return MariaDB
	}
	return PostgreSQL
}

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	log.Printf("Database Provisioner %s starting (PostgreSQL, MariaDB, MongoDB)...", version)

	if os.Getenv("ADMIN_SITE") == "true" {
		adminUser := os.Getenv("ADMIN_USER")
		adminPass := os.Getenv("ADMIN_PASSWORD")
		if adminUser == "" || adminPass == "" {
			log.Fatal("ADMIN_SITE=true requires ADMIN_USER and ADMIN_PASSWORD to be set")
		}
		go startAdminServer(getConfigPath())
	}

	if os.Getenv("USE_KUBERNETES_SECRETS") == "true" {
		secretsManager = initK8sSecretsManager()
	}

	go startBackupScheduler(getConfigPath())

	watchMode := os.Getenv("WATCH_MODE")
	if watchMode == "true" {
		runWatchMode()
	} else {
		runOnce()
	}
}

func runOnce() {
	configMu.RLock()
	config, err := loadConfig()
	configMu.RUnlock()
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// An unreachable server exits non-zero (after the reachable ones were
	// provisioned) so a Kubernetes Job or systemd unit retries or reports it.
	if err := processConfig(config); err != nil {
		log.Fatalf("Failed to process config: %v", err)
	}

	log.Println("Database provisioning completed")
}

func runWatchMode() {
	log.Println("Running in WATCH MODE - will monitor config file for changes")

	configPath := getConfigPath()
	var lastModTime time.Time
	var retryAt time.Time // set when a server was unreachable
	checkInterval := 10 * time.Second
	retryInterval := 60 * time.Second

	for {
		fileInfo, err := os.Stat(configPath)
		if err != nil {
			log.Printf("Error checking config file: %v", err)
			time.Sleep(checkInterval)
			continue
		}

		currentModTime := fileInfo.ModTime()

		changed := currentModTime.After(lastModTime)
		if changed || (!retryAt.IsZero() && time.Now().After(retryAt)) {
			if changed {
				log.Println("Config file changed, reprocessing...")
			} else {
				log.Println("Retrying servers that were unreachable...")
			}
			lastModTime = currentModTime
			retryAt = time.Time{}

			configMu.RLock()
			config, err := loadConfig()
			configMu.RUnlock()
			if err != nil {
				log.Printf("Failed to load config: %v", err)
				time.Sleep(checkInterval)
				continue
			}

			if err := processConfig(config); err != nil {
				log.Printf("Failed to process config: %v", err)
				if errors.Is(err, errServerUnreachable) {
					retryAt = time.Now().Add(retryInterval)
				}
			} else {
				log.Println("Config processed successfully")
			}
		}

		time.Sleep(checkInterval)
	}
}

func getConfigPath() string {
	configPath := os.Getenv("CONFIG_PATH")
	if configPath == "" {
		configPath = "/config/config.json"
	}
	return configPath
}

func loadConfig() (*Config, error) {
	configPath := getConfigPath()

	configData, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var config Config
	if err := json.Unmarshal(configData, &config); err != nil {
		return nil, fmt.Errorf("failed to parse config: %w", err)
	}

	// Validate configuration
	if len(config.Servers) == 0 {
		return nil, fmt.Errorf("at least one server configuration is required")
	}

	for i, server := range config.Servers {
		if server.RootConnectionString == "" && server.Deploy == nil {
			return nil, fmt.Errorf("server %d: root connection string (or a deploy block) is required", i)
		}
		if len(server.Databases) == 0 {
			// A server with no databases is valid — e.g. a freshly added
			// migration target that databases will be migrated onto.
			log.Printf("server %d (%s): no databases configured", i, server.Name)
		}
	}

	return &config, nil
}

func processConfig(config *Config) error {
	log.Println("========================================")
	log.Println("Backup configuration summary:")
	log.Println("| server | database | frequency |")
	log.Println("|---|---|---|")
	backupFound := false
	for serverIdx, server := range config.Servers {
		serverName := server.Name
		if serverName == "" {
			serverName = fmt.Sprintf("Server %d", serverIdx+1)
		}
		for _, db := range server.Databases {
			if db.Backup == nil {
				continue
			}
			frequency := "disabled"
			if db.Backup.Enabled {
				frequency = db.Backup.Schedule
				if frequency == "" {
					frequency = "daily"
				}
			}
			backupFound = true
			log.Printf("| %s | %s | %s |", serverName, db.Database, frequency)
		}
	}
	if !backupFound {
		log.Println("No backups configured")
	} else if err := checkBackupKey(config.BackupEncryptionKey); err != nil {
		log.Printf("WARNING: backups will fail: %v", err)
	} else {
		log.Printf("Backup encryption: %t", config.BackupEncryptionKey != "")
	}
	log.Println("========================================")

	deployPass(config)
	migrationPass(config)

	// Process each server
	unreachable := 0
	for serverIdx, server := range config.Servers {
		serverName := server.Name
		if serverName == "" {
			serverName = fmt.Sprintf("Server %d", serverIdx+1)
		}

		log.Printf("========================================")
		log.Printf("Processing server: %s", serverName)
		if server.DryRun {
			log.Printf("MODE: DRY RUN (no changes will be applied)")
		}
		log.Printf("========================================")

		if !server.IsActive() {
			log.Printf("%s is inactive, skipping server", serverName)
			continue
		}

		// Skip servers whose every database has already been migrated away —
		// no point opening a connection (and eating the retry timeout).
		if allDatabasesMigrated(server) {
			log.Printf("All databases on %s have been migrated away, skipping server", serverName)
			continue
		}

		if server.RootConnectionString == "" {
			// A deploy block that hasn't come up yet (see deployPass).
			log.Printf("No connection string for %s yet, skipping server", serverName)
			if !server.DryRun {
				unreachable++
			}
			continue
		}

		// Detect database type
		dbType := detectDBType(server.RootConnectionString)

		var connStr string
		if dbType == MariaDB {
			// Convert mariadb:// or mysql:// format to go-sql-driver/mysql DSN format
			// Expected input format: mysql://user:password@host:port/dbname
			// Expected output format: user:password@tcp(host:port)/dbname
			var dsnErr error
			if connStr, dsnErr = mariaDBDSN(server.RootConnectionString); dsnErr != nil {
				log.Printf("Invalid MariaDB connection string for %s: %v", serverName, dsnErr)
				log.Printf("Skipping server: %s", serverName)
				continue
			}

			log.Printf("Detected MariaDB/MySQL connection for %s", serverName)
		} else if dbType == MongoDB {
			connStr = server.RootConnectionString
			log.Printf("Detected MongoDB connection for %s", serverName)
		} else {
			connStr = server.RootConnectionString
			log.Printf("Detected PostgreSQL connection for %s", serverName)
		}

		// MongoDB doesn't use database/sql, handle separately
		if dbType == MongoDB {
			// Process each database configuration for this server
			for i, dbConfig := range server.Databases {
				log.Printf("Processing database %d/%d on %s: %s", i+1, len(server.Databases), serverName, dbConfig.Database)

				if dbConfig.Migrate != nil && dbConfig.Migrate.Completed {
					log.Printf("migrate: %s/%s migrated to %s, skipping provisioning and backups",
						serverName, dbConfig.Database, dbConfig.Migrate.TargetServer)
					continue
				}

				if server.DryRun {
					logDryRunK8sSecret(dbConfig, serverName)
				} else {
					var k8sErr error
					k8sCtx, k8sCancel := context.WithTimeout(context.Background(), 10*time.Second)
					dbConfig, k8sErr = applyK8sPassword(k8sCtx, server.RootConnectionString, dbConfig)
					k8sCancel()
					if k8sErr != nil {
						log.Printf("Failed to reconcile Kubernetes secret for %s on %s: %v", dbConfig.Database, serverName, k8sErr)
						continue
					}
				}

				created, provErr := provisionMongoDB(server.RootConnectionString, dbConfig, server.DryRun)
				if provErr != nil {
					log.Printf("Failed to provision MongoDB database %s on %s: %v", dbConfig.Database, serverName, provErr)
					if errors.Is(provErr, errServerUnreachable) {
						unreachable++
						break
					}
					continue
				}

				if created && !server.DryRun && dbConfig.Backup != nil && dbConfig.Backup.RestoreOnCreate {
					restoreDatabase(config, server, dbConfig, getConfigPath())
				}

				log.Printf("Successfully provisioned MongoDB database: %s with user: %s on %s", dbConfig.Database, dbConfig.User, serverName)
			}

			log.Printf("Completed processing server: %s", serverName)
			continue
		}

		// Connect to SQL database as root
		var db *sql.DB
		var err error

		if dbType == MariaDB {
			db, err = connectWithRetry("mysql", connStr, 5, 5*time.Second)
		} else {
			db, err = connectWithRetry("postgres", connStr, 5, 5*time.Second)
		}

		if err != nil {
			log.Printf("Failed to connect to %s: %v", serverName, err)
			log.Printf("Skipping server: %s", serverName)
			unreachable++
			continue
		}

		log.Printf("Connected to %s successfully", serverName)

		// Process each database configuration for this server
		for i, dbConfig := range server.Databases {
			log.Printf("Processing database %d/%d on %s: %s", i+1, len(server.Databases), serverName, dbConfig.Database)

			if dbConfig.Migrate != nil && dbConfig.Migrate.Completed {
				log.Printf("migrate: %s/%s migrated to %s, skipping provisioning and backups",
					serverName, dbConfig.Database, dbConfig.Migrate.TargetServer)
				continue
			}

			if server.DryRun {
				logDryRunK8sSecret(dbConfig, serverName)
			} else {
				var k8sErr error
				k8sCtx, k8sCancel := context.WithTimeout(context.Background(), 10*time.Second)
				dbConfig, k8sErr = applyK8sPassword(k8sCtx, server.RootConnectionString, dbConfig)
				k8sCancel()
				if k8sErr != nil {
					log.Printf("Failed to reconcile Kubernetes secret for %s on %s: %v", dbConfig.Database, serverName, k8sErr)
					continue
				}
			}

			var created bool
			var provErr error
			if dbType == MariaDB {
				created, provErr = provisionMariaDB(db, dbConfig, server.DryRun)
			} else {
				created, provErr = provisionPostgreSQL(db, connStr, dbConfig, server.DryRun)
			}
			if provErr != nil {
				log.Printf("Failed to provision database %s on %s: %v", dbConfig.Database, serverName, provErr)
				continue
			}

			if created && !server.DryRun && dbConfig.Backup != nil && dbConfig.Backup.RestoreOnCreate {
				restoreDatabase(config, server, dbConfig, getConfigPath())
			}

			log.Printf("Successfully provisioned database: %s with user: %s on %s", dbConfig.Database, dbConfig.User, serverName)
		}

		db.Close()
		log.Printf("Completed processing server: %s", serverName)
	}

	log.Printf("========================================")
	log.Printf("All servers processed")
	log.Printf("========================================")

	if unreachable > 0 {
		return fmt.Errorf("%d %w", unreachable, errServerUnreachable)
	}
	return nil
}

// errServerUnreachable marks a processConfig pass that skipped a server it
// couldn't connect to. Watch mode retries; the rest of the pass still ran.
var errServerUnreachable = errors.New("server(s) unreachable")

func migrationPass(config *Config) {
	// Migration pass — runs before normal provisioning so the backup fallback
	// works even when the source server's root connection is dead.
	for si, server := range config.Servers {
		if t, ok := serverDBType(server); !server.IsActive() || !ok || t != PostgreSQL {
			continue
		}
		for di, dbConfig := range server.Databases {
			if dbConfig.Migrate == nil || dbConfig.Migrate.Completed {
				continue
			}
			// A failed migration waits for the operator to fix the cause and
			// schedule it again; retrying on every pass would loop, since
			// recording the failure itself rewrites the config file.
			if dbConfig.Migrate.Error != "" {
				log.Printf("migrate: %s/%s -> %s failed earlier, not retrying until rescheduled: %s",
					server.Name, dbConfig.Database, dbConfig.Migrate.TargetServer, dbConfig.Migrate.Error)
				continue
			}
			if target := findServer(config, dbConfig.Migrate.TargetServer); target != nil && !target.IsActive() {
				log.Printf("migrate: %s/%s waits for %s to be activated", server.Name, dbConfig.Database, target.Name)
				continue
			} else if target != nil && target.RootConnectionString == "" {
				log.Printf("migrate: %s/%s waits for %s to be deployed", server.Name, dbConfig.Database, target.Name)
				continue
			}
			if server.DryRun {
				log.Printf("[DRY RUN] would migrate %s/%s to %s (confirm_drop=%v)",
					server.Name, dbConfig.Database, dbConfig.Migrate.TargetServer, dbConfig.Migrate.ConfirmDrop)
				continue
			}
			runMigration(config, si, server, di, dbConfig, getConfigPath())
		}
	}
}

func findServer(config *Config, name string) *DatabaseServer {
	for i := range config.Servers {
		if config.Servers[i].Name == name {
			return &config.Servers[i]
		}
	}
	return nil
}

func logDryRunK8sSecret(db DatabaseConfig, serverName string) {
	if db.MirrorSecret != "" && db.K8sSecret == "" {
		log.Printf("[DRY RUN] Would mirror config password into Kubernetes secret %s for %s on %s", db.MirrorSecret, db.Database, serverName)
	}
	if db.K8sSecret == "" {
		return
	}
	log.Printf("[DRY RUN] Would reconcile Kubernetes secret %s for %s on %s", db.K8sSecret, db.Database, serverName)
	if db.RequiresConnectString {
		log.Printf("[DRY RUN] Would store connection_string in Kubernetes secret %s for %s on %s", db.K8sSecret, db.Database, serverName)
	}
}

func connectWithRetry(driverName, connStr string, maxRetries int, delay time.Duration) (*sql.DB, error) {
	var db *sql.DB
	var err error

	for i := 0; i < maxRetries; i++ {

		db, err = sql.Open(driverName, connStr)
		if err != nil {
			log.Printf("Attempt %d/%d: Failed to open connection: %v", i+1, maxRetries, err)
			time.Sleep(delay)
			continue
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = db.PingContext(ctx)
		cancel()

		if err == nil {
			return db, nil
		}

		log.Printf("Attempt %d/%d: Failed to ping database: %v", i+1, maxRetries, err)
		db.Close()
		time.Sleep(delay)
	}

	return nil, fmt.Errorf("failed to connect after %d attempts: %w", maxRetries, err)
}

func provisionPostgreSQL(db *sql.DB, rootConnStr string, config DatabaseConfig, dryRun bool) (bool, error) {
	ctx := context.Background()

	if err := validateDatabaseConfig(PostgreSQL, config); err != nil {
		return false, err
	}

	// Check if user exists
	userExists, err := checkPostgreSQLUserExists(ctx, db, config.User)
	if err != nil {
		return false, fmt.Errorf("failed to check user existence: %w", err)
	}

	// Create user if it doesn't exist
	if !userExists {
		log.Printf("Creating user: %s", config.User)
		createUserSQL := fmt.Sprintf("CREATE USER %s WITH PASSWORD ", quoteIdentifier(config.User))

		if dryRun {
			log.Printf("[DRY RUN] Would execute: %s%s", createUserSQL, redactedLiteral)
		} else {
			if _, err := db.ExecContext(ctx, createUserSQL+pq.QuoteLiteral(config.Password)); err != nil {
				return false, fmt.Errorf("failed to create user: %w", err)
			}
			log.Printf("User %s created successfully", config.User)
		}
	} else {
		log.Printf("User %s already exists", config.User)
		// Update password if user exists
		updatePasswordSQL := fmt.Sprintf("ALTER USER %s WITH PASSWORD ", quoteIdentifier(config.User))

		if dryRun {
			log.Printf("[DRY RUN] Would execute: %s%s", updatePasswordSQL, redactedLiteral)
		} else {
			if _, err := db.ExecContext(ctx, updatePasswordSQL+pq.QuoteLiteral(config.Password)); err != nil {
				return false, fmt.Errorf("failed to update user password: %w", err)
			}
			log.Printf("Password updated for user %s", config.User)
		}
	}

	// Check if database exists
	dbExists, err := checkPostgreSQLDatabaseExists(ctx, db, config.Database)
	if err != nil {
		return false, fmt.Errorf("failed to check database existence: %w", err)
	}

	// Create database if it doesn't exist
	if !dbExists {
		log.Printf("Creating database: %s", config.Database)
		createDbSQL := fmt.Sprintf("CREATE DATABASE %s OWNER %s",
			quoteIdentifier(config.Database),
			quoteIdentifier(config.User))

		if dryRun {
			log.Printf("[DRY RUN] Would execute: %s", createDbSQL)
		} else {
			if _, err := db.ExecContext(ctx, createDbSQL); err != nil {
				if !isCollationVersionMismatch(err) {
					return false, fmt.Errorf("failed to create database: %w", err)
				}
				log.Printf("Collation version mismatch on template1, refreshing collation version and retrying")
				if _, err := db.ExecContext(ctx, "ALTER DATABASE template1 REFRESH COLLATION VERSION"); err != nil {
					return false, fmt.Errorf("failed to refresh template1 collation version: %w", err)
				}
				if _, err := db.ExecContext(ctx, createDbSQL); err != nil {
					return false, fmt.Errorf("failed to create database after collation refresh: %w", err)
				}
			}
			log.Printf("Database %s created successfully", config.Database)
		}
	} else {
		log.Printf("Database %s already exists", config.Database)
		// Update owner if database exists
		alterOwnerSQL := fmt.Sprintf("ALTER DATABASE %s OWNER TO %s",
			quoteIdentifier(config.Database),
			quoteIdentifier(config.User))

		if dryRun {
			log.Printf("[DRY RUN] Would execute: %s", alterOwnerSQL)
		} else {
			if _, err := db.ExecContext(ctx, alterOwnerSQL); err != nil {
				return false, fmt.Errorf("failed to alter database owner: %w", err)
			}
			log.Printf("Owner of database %s set to %s", config.Database, config.User)
		}
	}

	// Grant privileges based on configuration
	var grantSQL string
	if len(config.Permissions) > 0 {
		// Use explicit permissions if provided
		permissionsStr := strings.Join(config.Permissions, ", ")
		grantSQL = fmt.Sprintf("GRANT %s ON DATABASE %s TO %s",
			permissionsStr,
			quoteIdentifier(config.Database),
			quoteIdentifier(config.User))
	} else {
		// Default to all privileges
		grantSQL = fmt.Sprintf("GRANT ALL PRIVILEGES ON DATABASE %s TO %s",
			quoteIdentifier(config.Database),
			quoteIdentifier(config.User))
	}

	if dryRun {
		log.Printf("[DRY RUN] Would execute: %s", grantSQL)
	} else {
		if _, err := db.ExecContext(ctx, grantSQL); err != nil {
			return false, fmt.Errorf("failed to grant privileges: %w", err)
		}
	}

	if len(config.Extensions) > 0 {
		if err := provisionPostgreSQLExtensions(ctx, rootConnStr, config.Database, config.Extensions, dryRun); err != nil {
			return false, err
		}
	}

	return !dbExists, nil
}

func provisionPostgreSQLExtensions(ctx context.Context, rootConnStr, dbName string, extensions []string, dryRun bool) error {
	if dryRun {
		for _, ext := range extensions {
			log.Printf("[DRY RUN] Would execute on %s: CREATE EXTENSION IF NOT EXISTS %s", dbName, quoteIdentifier(ext))
		}
		return nil
	}

	u, err := url.Parse(rootConnStr)
	if err != nil {
		return fmt.Errorf("failed to parse connection string for extensions: %w", err)
	}
	u.Path = "/" + dbName
	dbConn, err := sql.Open("postgres", u.String())
	if err != nil {
		return fmt.Errorf("failed to open connection to %s for extensions: %w", dbName, err)
	}
	defer dbConn.Close()

	for _, ext := range extensions {
		createExtSQL := fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS %s", quoteIdentifier(ext))
		if _, err := dbConn.ExecContext(ctx, createExtSQL); err != nil {
			return fmt.Errorf("failed to create extension %s on %s: %w", ext, dbName, err)
		}
		log.Printf("Extension %s created/verified on database %s", ext, dbName)
	}
	return nil
}

func provisionMariaDB(db *sql.DB, config DatabaseConfig, dryRun bool) (bool, error) {
	ctx := context.Background()

	if err := validateDatabaseConfig(MariaDB, config); err != nil {
		return false, err
	}

	// Check if database exists before creating
	dbExists, err := checkMariaDBDatabaseExists(ctx, db, config.Database)
	if err != nil {
		return false, fmt.Errorf("failed to check database existence: %w", err)
	}

	// Create database if it doesn't exist
	log.Printf("Creating database if not exists: %s", config.Database)
	createDbSQL := fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci",
		mysqlIdentifier(config.Database))

	if dryRun {
		log.Printf("[DRY RUN] Would execute: %s", createDbSQL)
	} else {
		if _, err := db.ExecContext(ctx, createDbSQL); err != nil {
			return false, fmt.Errorf("failed to create database: %w", err)
		}
	}

	// Check if user exists
	userExists, err := checkMariaDBUserExists(ctx, db, config.User)
	if err != nil {
		return false, fmt.Errorf("failed to check user existence: %w", err)
	}

	if !userExists {
		// Create user
		log.Printf("Creating user: %s", config.User)
		createUserSQL := fmt.Sprintf("CREATE USER %s@'%%' IDENTIFIED BY ", mysqlLiteral(config.User))

		if dryRun {
			log.Printf("[DRY RUN] Would execute: %s%s", createUserSQL, redactedLiteral)
		} else {
			if _, err := db.ExecContext(ctx, createUserSQL+mysqlLiteral(config.Password)); err != nil {
				return false, fmt.Errorf("failed to create user: %w", err)
			}
			log.Printf("User %s created successfully", config.User)
		}
	} else {
		log.Printf("User %s already exists, updating password", config.User)
		// Update password
		updatePasswordSQL := fmt.Sprintf("ALTER USER %s@'%%' IDENTIFIED BY ", mysqlLiteral(config.User))

		if dryRun {
			log.Printf("[DRY RUN] Would execute: %s%s", updatePasswordSQL, redactedLiteral)
		} else {
			if _, err := db.ExecContext(ctx, updatePasswordSQL+mysqlLiteral(config.Password)); err != nil {
				return false, fmt.Errorf("failed to update user password: %w", err)
			}
			log.Printf("Password updated for user %s", config.User)
		}
	}

	// Grant privileges based on configuration
	var grantSQL string
	if len(config.Permissions) > 0 {
		// Use explicit permissions if provided
		permissionsStr := strings.Join(config.Permissions, ", ")
		grantSQL = fmt.Sprintf("GRANT %s ON %s.* TO %s@'%%'",
			permissionsStr,
			mysqlIdentifier(config.Database),
			mysqlLiteral(config.User))
	} else {
		// Default to all privileges
		grantSQL = fmt.Sprintf("GRANT ALL PRIVILEGES ON %s.* TO %s@'%%'",
			mysqlIdentifier(config.Database),
			mysqlLiteral(config.User))
	}

	if dryRun {
		log.Printf("[DRY RUN] Would execute: %s", grantSQL)
	} else {
		if _, err := db.ExecContext(ctx, grantSQL); err != nil {
			return false, fmt.Errorf("failed to grant privileges: %w", err)
		}
	}

	// Flush privileges
	if dryRun {
		log.Printf("[DRY RUN] Would execute: FLUSH PRIVILEGES")
	} else {
		if _, err := db.ExecContext(ctx, "FLUSH PRIVILEGES"); err != nil {
			return false, fmt.Errorf("failed to flush privileges: %w", err)
		}
	}

	log.Printf("Granted privileges on database %s to user %s", config.Database, config.User)

	return !dbExists, nil
}

func checkPostgreSQLUserExists(ctx context.Context, db *sql.DB, username string) (bool, error) {
	var exists bool
	query := "SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname = $1)"
	err := db.QueryRowContext(ctx, query, username).Scan(&exists)
	return exists, err
}

func checkPostgreSQLDatabaseExists(ctx context.Context, db *sql.DB, database string) (bool, error) {
	var exists bool
	query := "SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)"
	err := db.QueryRowContext(ctx, query, database).Scan(&exists)
	return exists, err
}

// isCollationVersionMismatch reports whether err is Postgres error XX000
// with a "collation version mismatch" message, raised against template1
// after the host's glibc/ICU collation library is upgraded out from under
// an existing cluster.
func isCollationVersionMismatch(err error) bool {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) {
		return false
	}
	return pqErr.Code == "XX000" && strings.Contains(pqErr.Message, "collation version mismatch")
}

func checkMariaDBUserExists(ctx context.Context, db *sql.DB, username string) (bool, error) {
	var count int
	query := "SELECT COUNT(*) FROM mysql.user WHERE user = ? AND host = '%'"
	err := db.QueryRowContext(ctx, query, username).Scan(&count)
	return count > 0, err
}

func checkMariaDBDatabaseExists(ctx context.Context, db *sql.DB, database string) (bool, error) {
	var count int
	query := "SELECT COUNT(*) FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ?"
	err := db.QueryRowContext(ctx, query, database).Scan(&count)
	return count > 0, err
}

// redactedLiteral stands in for a password in logged SQL.
const redactedLiteral = "'***'"

func quoteIdentifier(s string) string {
	return pq.QuoteIdentifier(s)
}

func mysqlIdentifier(s string) string {
	return "`" + strings.ReplaceAll(s, "`", "``") + "`"
}

// mysqlLiteral quotes s as a MariaDB/MySQL string literal. Backslashes are
// doubled because the default SQL mode treats them as escapes.
// ponytail: wrong under sql_mode=NO_BACKSLASH_ESCAPES (a backslash in a
// password is stored doubled); detect the mode if anyone runs that.
func mysqlLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

var (
	// Names also become backup directory names, so no path separators and
	// no leading dot.
	nameRe       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_$.-]*$`)
	extensionRe  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	permissionRe = regexp.MustCompile(`^[A-Za-z]+( [A-Za-z]+)*$`)
)

// PostgreSQL only has these privileges at database level; table privileges
// such as SELECT are rejected by GRANT ... ON DATABASE.
var pgDatabasePrivileges = map[string]bool{
	"CREATE": true, "CONNECT": true, "TEMPORARY": true, "TEMP": true,
	"ALL": true, "ALL PRIVILEGES": true,
}

func validName(kind, s string) error {
	if len(s) == 0 || len(s) > 63 || !nameRe.MatchString(s) {
		return fmt.Errorf("invalid %s name %q: use 1-63 characters from letters, digits, _ $ . - and do not start with . $ or -", kind, s)
	}
	return nil
}

// validateDatabaseConfig rejects names, permissions and extensions that can't
// be used safely in SQL statements and backup paths.
func validateDatabaseConfig(dbType DBType, db DatabaseConfig) error {
	if err := validName("database", db.Database); err != nil {
		return err
	}
	if err := validName("user", db.User); err != nil {
		return err
	}
	for _, ext := range db.Extensions {
		if !extensionRe.MatchString(ext) {
			return fmt.Errorf("invalid extension name %q", ext)
		}
	}
	for _, p := range db.Permissions {
		if !permissionRe.MatchString(p) {
			return fmt.Errorf("invalid permission %q", p)
		}
		if dbType == PostgreSQL && !pgDatabasePrivileges[strings.ToUpper(p)] {
			return fmt.Errorf("invalid permission %q: PostgreSQL databases only take CREATE, CONNECT, TEMPORARY or ALL (the user owns the database, so table privileges are implied)", p)
		}
	}
	return nil
}
