# Database Provisioner

A Go-based application that automates PostgreSQL, MariaDB/MySQL and MongoDB database and user provisioning. It runs in a Docker container or as a systemd service, creating databases with dedicated users based on a configuration file. Ideal for homelab users who want to easily setup the databases.  

## Features

- **Multi-database support**: Works with PostgreSQL, MariaDB, MongoDB and MySQL
- **Multi-platform packages**: Pre-built `.deb` and `.rpm` packages for x86_64 and ARM64
- **Deployment flexibility**: Docker, Kubernetes ConfigMaps, or systemd services
- Creates PostgreSQL users with specified passwords
- Creates databases with specified owners
- Sets proper ownership and privileges
- Handles existing databases and users (updates passwords and ownership)
- Connection retry logic for reliability
- Configurable via JSON
- **Watch mode**: Continuously monitors config file for changes
- **Admin web UI**: Optional browser-based interface to add databases and change passwords ([screenshots](#admin-web-ui))
- **Automated backups**: Scheduled daily or weekly backups with configurable retention (PostgreSQL: `pg_dump`, MariaDB: `mysqldump`, MongoDB: `mongodump`)
- **Encrypted backups**: Optional encryption with a key from the config ([how to enable](#enabling-encryption))
- **Auto-restore**: Optionally restores from the newest backup when a database is first created
- **Kubernetes native**: Works seamlessly with ConfigMaps
- **PostgreSQL extensions**: Automatically installs specified extensions into each database
- **Idempotent**: Safe to run multiple times
- **Full backup feature parity**: Both PostgreSQL and MariaDB support all backup features identically

## Configuration

Create a `config.json` file with your database server configurations. You can manage multiple database servers (PostgreSQL, MariaDB/MySQL and MongoDB) in a single configuration file.

### Single Server Configuration

```json
{
  "servers": [
    {
      "name": "Main PostgreSQL",
      "root_connection_string": "postgres://postgres:rootpassword@postgres:5432/postgres?sslmode=disable",
      "databases": [
        {
          "database": "app_db",
          "user": "app_user",
          "password": "securepassword123"
        }
      ]
    }
  ]
}
```

### Multi-Server Configuration (PostgreSQL + MariaDB + MongoDB)

```json
{
  "servers": [
    {
      "name": "Production PostgreSQL",
      "root_connection_string": "postgres://postgres:rootpassword@postgres-prod:5432/postgres?sslmode=disable",
      "databases": [
        {
          "database": "app_db",
          "user": "app_user",
          "password": "securepassword123"
        },
        {
          "database": "analytics_db",
          "user": "analytics_user",
          "password": "analyticspass456"
        }
      ]
    },
    {
      "name": "Production MariaDB",
      "root_connection_string": "mariadb://root:rootpassword@mariadb-prod:3306/",
      "databases": [
        {
          "database": "wordpress_db",
          "user": "wordpress_user",
          "password": "wppass123"
        }
      ]
    },
    {
      "name": "Production MongoDB",
      "root_connection_string": "mongodb://admin:rootpassword@mongo-prod:27017/admin",
      "databases": [
        {
          "database": "app_db",
          "user": "app_user",
          "password": "securepassword123",
          "backup": {
            "enabled": true,
            "schedule": "daily",
            "keep_count": 7
          }
        }
      ]
    }
  ]
}
```

### Configuration Fields

- `backup_encryption_key`: Optional passphrase (20+ characters) that encrypts new backups (see [Enabling encryption](#enabling-encryption))
- `servers`: Array of database server configurations
  - `name`: Friendly name for the server (used in logs and backup directory names)
  - `root_connection_string`: Database connection string with superuser credentials
    - PostgreSQL: `postgres://user:pass@host:port/database?sslmode=disable`
    - MariaDB: `mariadb://user:pass@host:port/` or `mysql://user:pass@host:port/`
    - MongoDB: `mongodb://user:pass@host:port/admin` or `mongodb+srv://user:pass@host/admin`
    - Leave it out when `deploy` is set; the provisioner fills it in.
  - `active`: Optional, default `true`. Set `false` to keep a server in the config and the admin UI without using it: the provisioner doesn't deploy it, connect to it, migrate databases onto it or back it up until it is activated (in the UI, or by setting it back to `true` or removing the field). Deactivating a server that is already deployed doesn't stop it.
  - `deploy`: Optional. Have the provisioner run this server in Kubernetes (see [Deploying a Database Server](#deploying-a-database-server))
    - `name`: Kubernetes name of the Deployment and Service (lowercase letters, digits and `-`)
    - `image`: Database image, e.g. `postgres:18`, `mariadb:11`, `mongo:8`
    - `password`: Root password. Leave it out to generate one.
    - `storage`: Size of the data volume (default `5Gi`)
    - `data_path`: Optional host directory for the data, e.g. `/disks/Data1/k3s/pg18/data`. Creates a `hostPath` PersistentVolume bound to the claim; without it the claim uses the default storage class. Must be under `DEPLOY_DATA_ROOT`; without that variable `data_path` is refused.
  - `databases`: Array of database configurations for this server
    - `database`: Name of the database to create. Names (and `user`) may use letters, digits and `_ $ . -`, up to 63 characters, and can't start with `.`, `$` or `-`.
    - `user`: Username to create/manage
    - `password`: Password for the user
    - `permissions`: Optional list of privileges to grant instead of all privileges. MariaDB/MySQL: any privileges valid on a database, e.g. `["SELECT", "INSERT", "UPDATE"]`. PostgreSQL: database-level privileges only (`CREATE`, `CONNECT`, `TEMPORARY`); the user owns the database, so it always has full rights on its tables. Ignored for MongoDB.
    - `requires_connect_string`: `true` to also store a full connection string (e.g. `postgres://user:pass@host:port/db`) under the `connection_string` key of the managed Kubernetes Secret. Only takes effect when `USE_KUBERNETES_SECRETS=true` — see [Kubernetes Secrets Mode](#kubernetes-secrets-mode).
    - `mirror_secret`: Transition aid. Name of a Kubernetes Secret to fill with the current config `password` (plus `connection_string` if `requires_connect_string`). The config stays the source of truth and the Secret is rewritten if it drifts, so you can point an app at the Secret and test it before cutting over (cutover = remove `password`, set `k8s_secret`, or use "Move to Secret" in the admin UI). Needs `USE_KUBERNETES_SECRETS=true`; ignored when `k8s_secret` is set.
    - `extensions`: Optional list of PostgreSQL extensions to install in the database (e.g. `["uuid-ossp", "pgcrypto"]`). Each extension is created with `CREATE EXTENSION IF NOT EXISTS`. Not supported for MariaDB.
    - `backup`: Optional backup configuration (see [Backups](#backups))
      - `enabled`: `true` to enable scheduled backups
      - `schedule`: `"daily"` or `"weekly"` (weekly runs on Sundays at midnight)
      - `keep_count`: Number of backup files to retain (0 = keep all)
      - `restore_on_create`: `true` to restore from the newest backup when the database is first created

**Note**: The application automatically detects the database type for each server based on the connection string prefix. The `extensions` field is PostgreSQL-only and is ignored for MariaDB and MongoDB servers.

### PostgreSQL Extensions

Add an `extensions` array to any PostgreSQL database entry to have those extensions installed automatically:

```json
{
  "database": "app_db",
  "user": "app_user",
  "password": "securepassword123",
  "extensions": ["uuid-ossp", "pgcrypto", "pg_trgm"]
}
```

Each extension is installed with `CREATE EXTENSION IF NOT EXISTS`, so it is safe to run repeatedly. Extensions are installed by the root/superuser connection and are available to the database user immediately after provisioning. This field is PostgreSQL-only and is ignored for MariaDB servers.

## Usage

### Using Docker Compose (Recommended)

**Single Database Server:**

1. Create your `config.json` file (see examples above)
2. Run the stack:

```bash
docker-compose up --build
```

**Multiple Database Servers (PostgreSQL + MariaDB):**

1. Create `config-multi.json` with multiple servers
2. Run with the multi-server compose file:

```bash
docker-compose -f docker-compose-multi.yml up --build
```

This will:
- Start PostgreSQL and MariaDB containers
- Build and run the provisioner
- Create all configured databases and users on both servers

### Using Docker Directly

1. Pull the published image (amd64 and arm64), or build it yourself:

```bash
docker pull ghcr.io/harnish/homelab_db_provisioner:latest
# or
docker build -t homelab-db-provisioner .
```

2. Run the container (assuming PostgreSQL is accessible):

```bash
docker run -v $(pwd)/config.json:/config/config.json:ro homelab-db-provisioner
```

### Using Kubernetes with ConfigMaps

The application supports Kubernetes ConfigMaps and can run in two modes:

#### 1. Deployment Mode (Continuous Watch)

Deploy as a long-running pod that watches for ConfigMap changes:

```bash
kubectl apply -f kubernetes-deployment.yaml
```

When you update the ConfigMap:
```bash
kubectl edit configmap homelab-db-provisioner-config
```

The pod will automatically detect changes within ~10 seconds and reprocess the configuration.

**Note**: Kubernetes ConfigMap updates can take 60+ seconds to propagate to mounted volumes. For faster updates, consider using a Job or CronJob approach.

#### 2. Job Mode (Run Once)

Run as a one-time Job:

```bash
kubectl apply -f kubernetes-job.yaml
```

This is useful for:
- Initial database setup
- Scheduled provisioning with CronJobs
- CI/CD pipelines

#### 3. Using Secrets (Recommended for Production)

For sensitive credentials, use Kubernetes Secrets:

```bash
kubectl apply -f kubernetes-with-secrets.yaml
```

This approach:
- Stores connection strings and passwords in Secrets
- Uses an init container to interpolate values
- Keeps the ConfigMap for non-sensitive configuration

### Editing Config on the Fly

#### Docker Compose
Edit `config.json` and set `WATCH_MODE=true`:
```yaml
environment:
  WATCH_MODE: "true"
```
The container will detect changes within 10 seconds.

#### Kubernetes
Update the ConfigMap:
```bash
kubectl edit configmap homelab-db-provisioner-config
# or
kubectl apply -f updated-config.yaml
```

The pod will automatically detect and apply changes.

### Running Locally

1. Install dependencies:

```bash
go mod download
```

2. Run the application:

```bash
# Run once
CONFIG_PATH=./config.json go run main.go

# Run in watch mode
WATCH_MODE=true CONFIG_PATH=./config.json go run main.go
```

## Connection String Format

### PostgreSQL
```
postgres://username:password@host:port/database?sslmode=disable
```

Example:
```
postgres://postgres:mypassword@localhost:5432/postgres?sslmode=disable
```

### MariaDB/MySQL
```
mariadb://username:password@host:port/
```
or
```
mysql://username:password@host:port/
```

Example:
```
mariadb://root:mypassword@localhost:3306/
```

**Note**: For MariaDB, you can use either `mariadb://` or `mysql://` as the protocol - both work the same way.

### MongoDB
```
mongodb://username:password@host:port/admin
```
or for Atlas / SRV records:
```
mongodb+srv://username:password@cluster.example.com/admin
```

Example:
```
mongodb://admin:mypassword@localhost:27017/admin
```

The root connection string must point to the `admin` database so the provisioner can create users and list databases. Standard MongoDB URI options (e.g. `?authSource=admin&tls=true`) are passed through unchanged.

## Behavior

- **Idempotent**: Safe to run multiple times
- **PostgreSQL**:
  - If a user exists: Updates the password
  - If a database exists: Updates the owner
  - Grants all privileges on the database to the user
- **MariaDB/MySQL**:
  - Creates database with UTF8MB4 character set
  - If a user exists: Updates the password
  - Grants all privileges on the database to the user unless specified
  - Automatically flushes privileges after changes
- **MongoDB**:
  - Connects to the `admin` database using the root connection string
  - Creates the user, or updates its password and role in place if it already exists
  - Grants the `readWrite` role on the target database
  - Creates a `{database}_data` collection on first run to materialize the database (MongoDB databases are created implicitly when data is first written)
- Includes connection retry logic (5 attempts with 5-second delays)
- If a server stays unreachable, the other servers are still provisioned. Watch mode then tries again every 60 seconds; a one-shot run exits with status 1 so a Kubernetes Job or systemd unit retries or reports the failure
- Automatically detects database type from connection string

## Admin Web UI

An optional browser-based interface lets you add new database entries and change passwords without editing the config file manually. Changes are written to disk and picked up automatically when running in watch mode.

![Admin UI overview: servers with per-database backup and migration status, plus Add Database and Add Server forms](docs/screenshots/admin-overview.png)

Each server lists its health first (failed or pending migrations, overdue or missing backups, migrated entries to clean up), then one row per database. **Manage** opens that database's password, backup, and migration controls:

![A database row expanded to show its password, backup, and migration controls](docs/screenshots/admin-manage.png)

The UI follows your operating system's light or dark setting:

![Admin UI in dark mode with a pending migration expanded](docs/screenshots/admin-dark.png)

<sub>Screenshots use sample data; no real credentials are shown.</sub>

### Enabling the Admin UI

Set all three environment variables:

```bash
ADMIN_SITE=true ADMIN_USER=admin ADMIN_PASSWORD=secret
```

| Variable | Description |
|----------|-------------|
| `ADMIN_SITE` | Set to `true` to enable the admin server |
| `ADMIN_USER` | Username for HTTP Basic Auth |
| `ADMIN_PASSWORD` | Password for HTTP Basic Auth |
| `ADMIN_PORT` | Port to listen on (default: `8080`) |

### Example (Docker)

```bash
docker run \
  -e ADMIN_SITE=true \
  -e ADMIN_USER=admin \
  -e ADMIN_PASSWORD=secret \
  -e WATCH_MODE=true \
  -p 8080:8080 \
  -v $(pwd)/config.json:/config/config.json \
  homelab-db-provisioner
```

Then open `http://localhost:8080` in your browser. You will be prompted for the username and password you set above.

### Features

- **Status at a glance**: each server summarizes what needs attention (failed or pending migrations, overdue backups, databases with no backup yet, migrated entries to clean up), and each database row shows its user, access, extensions, backup schedule with last backup age, and migration state
- **Passwords**: show a database's current password on request (never in the URL, never cached), generate a new random one, or set your own. In [Kubernetes Secrets Mode](#kubernetes-secrets-mode) the UI shows each Secret's name and rotates it instead; read the password with `kubectl`
- **Backups**: edit each database's backup settings (enabled, schedule, keep count, restore-on-create). See [Backups](#backups) for what these fields do
- **Migrations** (PostgreSQL): schedule a move to another PostgreSQL server, optionally dropping the source after a verified copy (you type the database name to confirm), cancel a pending migration, or clear a completed one. A successful migration moves the database's entry onto the target server, so it is listed, provisioned and backed up there. The app isn't repointed for you: if the database uses a provisioner-managed Secret with `requires_connect_string` (Secrets mode), its `connection_string` is updated and you restart the app's pods; otherwise the UI and log say to change the app's connection settings by hand. The moved entry is flagged until you mark that done
- **Add a database** to any server, with optional custom permissions and backup settings
- **Activate or deactivate a server**: an inactive server stays listed (handy for servers you support but don't run yet) and nothing deploys, connects to or backs it up. New servers are active unless you uncheck "Active" when adding them
- **Add a server**, optionally in dry-run mode (SQL is logged, not executed), either from a root connection string or by deploying a new one from an image (the optional "Or deploy a new database server in Kubernetes" section; see [Deploying a Database Server](#deploying-a-database-server))
- **Guardrails**: password changes, secret rotation, and clearing a migration ask for confirmation, and an edit is refused if its database row was moved or renamed in the config file after the page loaded
- **Light and dark themes** that follow your operating system setting

> **Note:** The admin UI is most useful with `WATCH_MODE=true`. In one-shot mode the process exits after the first run and the UI has no time to apply changes.

### JSON API

Every admin action is also available as a JSON API under `/api/servers`, using the same `ADMIN_USER`/`ADMIN_PASSWORD` Basic Auth credentials as the web UI. Useful for scripting.

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/api/servers` | List all servers (with nested databases) |
| `GET` | `/api/servers/{si}` | Get one server |
| `POST` | `/api/servers` | Create a server |
| `PATCH` | `/api/servers/{si}` | Update a server |
| `DELETE` | `/api/servers/{si}` | Delete a server (and its databases) |
| `GET` | `/api/servers/{si}/databases` | List databases on a server |
| `GET` | `/api/servers/{si}/databases/{di}` | Get one database |
| `POST` | `/api/servers/{si}/databases` | Create a database |
| `PATCH` | `/api/servers/{si}/databases/{di}` | Update a database |
| `DELETE` | `/api/servers/{si}/databases/{di}` | Delete a database entry |
| `POST` | `/api/servers/{si}/databases/{di}/migrate` | Copy a PostgreSQL database to another server |

`{si}` and `{di}` are array indices (0-based), the same ones used by the web UI's `server_index`/`db_index` form fields. They are not stable IDs — deleting an earlier entry shifts the indices after it. Responses never include the `password` field, matching the web UI (which also never displays a stored password), and the password inside `root_connection_string` is replaced with `REDACTED`. When updating a server, send the real connection string; one containing the placeholder is rejected.

Requests are rejected with `400` when a database or user name has characters outside letters, digits and `_ $ . -`, when a permission or extension name is malformed, when a server already has a database of that name, or when a server name is empty or matches an existing one.

`GET /healthz` returns `200` without authentication, for Kubernetes liveness and readiness probes.

> **Note:** `DELETE` only removes the entry from `config.json`. It does not run `DROP DATABASE`/`DROP USER` against the real server — dropping the actual database/user is intentionally out of scope.

**List servers:**

```bash
curl -s -u "$ADMIN_USER:$ADMIN_PASSWORD" http://localhost:8080/api/servers | jq
```

**Create a server:**

```bash
curl -s -u "$ADMIN_USER:$ADMIN_PASSWORD" -X POST http://localhost:8080/api/servers \
  -H "Content-Type: application/json" \
  -d '{"name":"Prod Postgres","root_connection_string":"postgres://root:pass@host:5432/postgres"}'
```

Or have the provisioner deploy it: send a `deploy` block (same fields as in the config, see [Deploying a Database Server](#deploying-a-database-server)) instead of `root_connection_string`. Exactly one of the two is required, and a deploy name already used by another server is rejected.

```bash
curl -s -u "$ADMIN_USER:$ADMIN_PASSWORD" -X POST http://localhost:8080/api/servers \
  -H "Content-Type: application/json" \
  -d '{"name":"MariaDB 11","deploy":{"name":"mariadb11","image":"mariadb:11","storage":"5Gi"}}'
```

Server responses include `type` (`postgres`, `mariadb` or `mongodb`, from the connection string or, before a deploy server has run, its image) and the `deploy` block without its `password`.

**Update a server** (only send the fields you want to change):

```bash
curl -s -u "$ADMIN_USER:$ADMIN_PASSWORD" -X PATCH http://localhost:8080/api/servers/0 \
  -H "Content-Type: application/json" \
  -d '{"dry_run":true}'   # or '{"active":false}' to deactivate it
```

**Delete a server:**

```bash
curl -s -u "$ADMIN_USER:$ADMIN_PASSWORD" -X DELETE http://localhost:8080/api/servers/0
```

**List databases on a server:**

```bash
curl -s -u "$ADMIN_USER:$ADMIN_PASSWORD" http://localhost:8080/api/servers/0/databases | jq
```

**Create a database:**

```bash
curl -s -u "$ADMIN_USER:$ADMIN_PASSWORD" -X POST http://localhost:8080/api/servers/0/databases \
  -H "Content-Type: application/json" \
  -d '{"database":"myapp","user":"myapp_user","password":"s3cret"}'
```

**Update a database** (e.g. rotate password and enable weekly backups):

```bash
curl -s -u "$ADMIN_USER:$ADMIN_PASSWORD" -X PATCH http://localhost:8080/api/servers/0/databases/0 \
  -H "Content-Type: application/json" \
  -d '{"password":"newsecret","backup":{"enabled":true,"schedule":"weekly","keep_count":4}}'
```

**Delete a database entry:**

```bash
curl -s -u "$ADMIN_USER:$ADMIN_PASSWORD" -X DELETE http://localhost:8080/api/servers/0/databases/0
```

**Migrate a database** (stop the app first; the source is always kept):

```bash
curl -s -u "$ADMIN_USER:$ADMIN_PASSWORD" -X POST http://localhost:8080/api/servers/0/databases/0/migrate \
  -H "Content-Type: application/json" \
  -d '{"database":"myapp","target_server":"PostgreSQL 19"}'   # add "check":true to only validate
```

It runs in the background. Poll `GET /api/servers`: on success the entry moves to the target server (with `migrated_from`), on failure it stays and gets `migrate.error`. Unlike the admin UI's migration, this one fails if the source is unreachable rather than restoring the newest backup.

## Kubernetes Secrets Mode

When `USE_KUBERNETES_SECRETS=true`, the provisioner ignores the `password`
field in `config.json` for every database entry. Instead, for each database
it gets-or-creates a Kubernetes `Secret` containing a randomly generated
password, and uses that password to create/update the database user. The
`password` field in `config.json` is never read or overwritten in this mode
— leave it blank or filled with a placeholder, it's ignored either way.

**This mode only works when the provisioner is running inside a Kubernetes
pod.** It uses in-cluster configuration (the pod's ServiceAccount token and
CA certificate) to talk to the Kubernetes API — there is no support for
running this mode via systemd or plain Docker outside a cluster.

### Secret naming

One Secret is created per database entry, named:

```
<slugified-server-name>-<slugified-database-name>-credentials
```

For example, a server named `"Main PostgreSQL"` with a database `"app_db"`
gets a Secret named `main-postgresql-app-db-credentials`. Each Secret has a
`password` key, plus a `connection_string` key when that database's
`requires_connect_string` is `true` (see below).

### Storing a full connection string

Set `requires_connect_string: true` on a database entry to have the
provisioner also write a ready-to-use connection string — e.g.
`postgres://app_user:<password>@host:5432/app_db` — into the
`connection_string` key of that database's Secret, built from the server's
`root_connection_string` host/port plus the managed user/password/database.
This saves downstream consumers (deploy-time secret injectors, etc.) from
having to assemble or embed the URL themselves. If the flag is turned on
after the Secret already exists, the key is backfilled in on the next run.
Rotating the secret from the admin UI (`POST /rotate-secret`) refreshes
`connection_string` along with `password`.

### Required RBAC

The pod's ServiceAccount needs permission to read and write Secrets in its
namespace:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: homelab-db-provisioner-secrets
  namespace: default
rules:
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["get", "list", "create", "update", "patch"]
# Only needed for servers with a "deploy" block.
- apiGroups: [""]
  resources: ["services", "persistentvolumeclaims"]
  verbs: ["get", "create"]
- apiGroups: ["apps"]
  resources: ["deployments"]
  verbs: ["get", "create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: homelab-db-provisioner-secrets
  namespace: default
subjects:
- kind: ServiceAccount
  name: homelab-db-provisioner
  namespace: default
roleRef:
  kind: Role
  name: homelab-db-provisioner-secrets
  apiGroup: rbac.authorization.k8s.io
---
# Only needed for deploy blocks with data_path: PersistentVolumes are cluster-wide.
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: homelab-db-provisioner-pv
rules:
- apiGroups: [""]
  resources: ["persistentvolumes"]
  verbs: ["get", "create"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: homelab-db-provisioner-pv
subjects:
- kind: ServiceAccount
  name: homelab-db-provisioner
  namespace: default
roleRef:
  kind: ClusterRole
  name: homelab-db-provisioner-pv
  apiGroup: rbac.authorization.k8s.io
```

`kubernetes-deployment.yaml`, `kubernetes-job.yaml`, and
`kubernetes-with-secrets.yaml` already include this Role/RoleBinding and a
`serviceAccountName` — just uncomment the `USE_KUBERNETES_SECRETS` env var
in whichever manifest you use.

**Security note:** RBAC can't restrict access by Secret name pattern, so
this grants the provisioner read/write access to *all* Secrets in its
namespace — the same trust level it already has via its root database
connection-string Secret. Run it in a dedicated namespace if you want
tighter isolation.

### Using the generated secret in your own app

Reference the generated Secret from your application's Deployment the same
way you'd reference any Kubernetes Secret:

```yaml
env:
- name: DB_PASSWORD
  valueFrom:
    secretKeyRef:
      name: main-postgresql-app-db-credentials
      key: password
```

Or inspect it directly:

```bash
kubectl get secret main-postgresql-app-db-credentials -n default \
  -o jsonpath='{.data.password}' | base64 -d
```

The admin UI (see [Admin Web UI](#admin-web-ui)) shows the exact secret name
for each database when this mode is enabled.

### Rotating a password

With the admin UI enabled, each database row shows its Secret name and a
**Rotate** button. Clicking it generates a new password and updates the
Secret in place — the provisioner picks up the new password on its next
reconcile pass (immediately in watch mode). There is no automatic rotation
schedule; rotation is manual.

## Deploying a Database Server

Give a server a `deploy` block instead of a `root_connection_string`, and the
provisioner runs the database server for you in its own namespace:

```json
{
  "name": "Postgres 18",
  "deploy": { "name": "pg18", "image": "postgres:18" },
  "databases": [{ "database": "app_db", "user": "app_user", "password": "..." }]
}
```

[`config-deploy.json`](config-deploy.json) is a complete example with one
server per supported type: `postgres:19` (active), and `mariadb:11` and
`mongo:8` listed with `"active": false` so they are shown in the admin UI but
not deployed until you activate them. Use the Debian-based images
(`postgres:19`, not `postgres:19-alpine`): a data directory set up by one
can't be opened by the other, because their collation libraries differ.

On each pass, if any of these are missing it creates them, all named `pg18`
except the Secret:

- Secret `pg18-root` (key `password`): the root password, from `deploy.password` or generated
- With `data_path`: PersistentVolume `<namespace>-pg18` (`hostPath`, created if the directory is missing, `Retain`), reserved for the claim
- PersistentVolumeClaim (`ReadWriteOnce`, `storage` size; default storage class unless `data_path` is set)
- Deployment (1 replica, `Recreate`) running `image` with the password from the Secret
- Service on the database's port

It then writes `root_connection_string` into the config (e.g.
`postgres://postgres:<pw>@pg18.<namespace>.svc:5432/postgres?sslmode=disable`)
and provisions `databases` on it as usual. Backups, migrations and the admin
UI use that connection string. Until the pod is ready the server counts as
unreachable, so watch mode retries a minute later.

- The database type comes from the image name: `postgres`/`postgis`, `mariadb`/`mysql`, or `mongo`. Until the server has a connection string, the admin UI, the API and migrations use that type too, and a migration onto it waits until it is deployed.
- Only Docker Hub official images are deployed by default (`postgres:19`, `docker.io/library/mariadb:11`, ...), because a deploy runs the image with the root password in the provisioner's namespace. Allow others with `DEPLOY_ALLOWED_IMAGES`, e.g. `postgis/postgis,registry.example.com/db/` (an entry ending in `/` allows everything under it).
- A deploy name can be reused after its server is removed from the config, as long as the new image is the same type of database: the leftover objects are picked up as they are. If they run another type, the deploy is refused until you delete them (`kubectl delete deployment,service,pvc <name>` and `secret <name>-root`) or pick another name.
- The default admin user is used: `postgres` for PostgreSQL, `root` for MariaDB/MySQL and MongoDB.
- Existing objects are never changed. Changing `image`, `password` or `storage` later has no effect; edit or delete the objects with `kubectl`. The images only read the password when they first set up the volume, so the Secret's password wins over a changed `deploy.password`.
- An object with that name that the provisioner didn't create (no `app.kubernetes.io/managed-by: homelab-db-provisioner` label) is an error, not taken over.
- A set `password` may only use letters, digits and `- . _ ~ $ & + , ; =`, so it can go in a connection string unescaped.
- `hostPath` is a directory on whichever node runs the pod, so `data_path` must be on storage every node mounts at the same path (e.g. NFS), or the data stays behind when the pod moves.
- Needs to run inside a Kubernetes pod (with or without `USE_KUBERNETES_SECRETS`) and the extra RBAC rules for services, persistentvolumeclaims and deployments shown in [Required RBAC](#required-rbac), plus the `homelab-db-provisioner-pv` ClusterRole when `data_path` is used.

## Backups

The provisioner can automatically back up databases using `pg_dump` (PostgreSQL), `mysqldump` (MariaDB/MySQL), or `mongodump` (MongoDB). All three support:
- **Scheduled backups**: Daily or weekly automation
- **Compression**: All backups are gzip-compressed
- **Retention management**: Automatic pruning of old backups
- **Auto-restore**: Restoring newest backup when a database is first created
- **Incremental updates**: Backups run seamlessly without blocking provisioning

Backups are compressed with gzip and stored next to the config file.

> **MongoDB tools**: the Docker image includes `mongodump` and `mongorestore`. When running the binary directly (deb/rpm or `go build`), install the [MongoDB Database Tools](https://www.mongodb.com/try/download/database-tools) yourself.

### Directory Structure

Backups are written to a `backups/` subdirectory alongside `config.json`, organized by server name and database:

```
backups/
  production-postgresql/
    app_db/
      app_db_2024-01-15.sql.gz
      app_db_2024-01-16.sql.gz
    analytics_db/
      analytics_db_2024-01-15.sql.gz
  production-mariadb/
    wordpress_db/
      wordpress_db_2024-01-15.sql.gz
  production-mongodb/
    app_db/
      app_db_2024-01-15.archive.gz
      app_db_2024-01-16.archive.gz
```

MongoDB backups use the `.archive.gz` extension (mongodump archive format) rather than `.sql.gz`.

### Encryption

Backups are unencrypted by default. With a `backup_encryption_key` set, every new backup is encrypted, for all database types, both on disk and in S3.

#### Enabling encryption

1. **Upgrade the provisioner first**, to a version that supports `backup_encryption_key`. An older version ignores the key, keeps writing unencrypted backups, and drops the key the next time it saves the config.

2. **Generate a key** (any passphrase of at least 20 characters works):

   ```bash
   openssl rand -hex 32
   ```

3. **Save the key somewhere other than this host**, such as a password manager. Without it the backups can't be recovered, by you or anyone else.

4. **Add it to the top level of `config.json`**, next to `servers` (not inside a server or database):

   ```json
   {
     "backup_encryption_key": "<your key>",
     "servers": [ ... ]
   }
   ```

   Keep the file readable only by the user the provisioner runs as (`chmod 600 config.json`).

5. **Check the log.** In watch mode the change is picked up within seconds; otherwise restart the provisioner. The backup summary should end with:

   ```
   Backup encryption: true
   ```

   `WARNING: backups will fail` means the key is too short. Backups then fail rather than being written unencrypted.

The next scheduled backup is encrypted and has an extra `.age` suffix, e.g. `app_db_2024-01-15.sql.gz.age`. Each database still needs `backup.enabled: true`.

#### Restoring

Auto-restore and the migration fallback decrypt automatically. To recover a backup by hand, use the standard [age](https://age-encryption.org) tool, which prompts for the key:

```bash
age -d app_db_2024-01-15.sql.gz.age | gunzip > app_db.sql             # PostgreSQL, MariaDB
age -d -o app_db.archive.gz app_db_2024-01-15.archive.gz.age          # MongoDB, for mongorestore --gzip --archive=app_db.archive.gz
```

#### Good to know

- Existing unencrypted backups, local and in S3, are not converted. They still restore, and age out through `keep_count`. Delete them yourself if they must not stay around.
- Only one key is used at a time. After changing it, backups made with the old key have to be decrypted by hand with that key, so keep it until they have aged out.
- To turn encryption off, remove the key. Backups already encrypted then can't be auto-restored until it is set again.
- The key sits in `config.json`, next to the local backups. It protects copies stored elsewhere (S3), not against someone who can read the config directory.

### Scheduling

- **Daily**: runs at midnight every day
- **Weekly**: runs at midnight every Sunday
- **Catch-up**: two minutes after startup, any enabled backup with no file from today (daily) or the last seven days (weekly) is taken straight away, so a restart across midnight doesn't skip a backup

Backups only run while the provisioner is running. Use `WATCH_MODE=true` (or a Kubernetes Deployment) to keep it running long-term.

### Configuration Example

```json
{
  "servers": [
    {
      "name": "Production PostgreSQL",
      "root_connection_string": "postgres://postgres:rootpassword@postgres:5432/postgres?sslmode=disable",
      "databases": [
        {
          "database": "app_db",
          "user": "app_user",
          "password": "securepassword123",
          "backup": {
            "enabled": true,
            "schedule": "daily",
            "keep_count": 7,
            "restore_on_create": true
          }
        }
      ]
    }
  ]
}
```

### Auto-Restore on Create

When `restore_on_create` is `true`, the provisioner will automatically restore the newest available backup into a database the first time it is created. This is useful for:

- Migrating a database to a new server
- Recreating a database from scratch
- Spinning up a fresh environment pre-populated with data

The restore is skipped silently if no backup files exist yet.

### Docker: Persisting Backups

Mount a host directory so backups survive container restarts:

```bash
docker run \
  -e WATCH_MODE=true \
  -v $(pwd)/config.json:/config/config.json \
  -v $(pwd)/backups:/config/backups \
  homelab-db-provisioner
```

### Kubernetes: Persisting Backups

Add a PersistentVolumeClaim and mount it at the same path as the config directory so the `backups/` subdirectory is preserved across pod restarts.

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `CONFIG_PATH` | `/config/config.json` | Path to configuration file |
| `WATCH_MODE` | `false` | `true` to monitor config file and reprocess on changes |
| `ADMIN_SITE` | — | Set to `true` to enable the admin web UI |
| `ADMIN_USER` | — | Basic Auth username for admin UI (required when `ADMIN_SITE=true`) |
| `ADMIN_PASSWORD` | — | Basic Auth password for admin UI (required when `ADMIN_SITE=true`) |
| `ADMIN_PORT` | `8080` | Port for the admin web UI |
| `DEPLOY_ALLOWED_IMAGES` | — | Comma-separated image repositories a deploy may use besides Docker Hub official images (e.g. `postgis/postgis,registry.example.com/db/`; a trailing `/` allows everything under it). |
| `DEPLOY_DATA_ROOT` | — | Directory every deploy `data_path` must be under (e.g. `/disks`). Unset = `data_path` is refused. See [Deploying a Database Server](#deploying-a-database-server). |
| `USE_KUBERNETES_SECRETS` | `false` | `true` to generate per-database passwords into Kubernetes Secrets instead of using `config.json` passwords. Requires running inside a Kubernetes pod. See [Kubernetes Secrets Mode](#kubernetes-secrets-mode). |

## Security Considerations

What the provisioner needs and what it does and doesn't protect:

- **It holds superuser credentials.** Every `root_connection_string` is a database superuser login. Treat the provisioner's config, pod and host accordingly.
- **`config.json` stores passwords in plain text** unless you use [Kubernetes Secrets Mode](#kubernetes-secrets-mode). The provisioner writes it with mode `0600`; keep it out of git and out of world-readable ConfigMaps.
- **The admin UI and API use HTTP Basic Auth over plain HTTP.** Anyone on the network path can read the admin password. Put it behind a TLS-terminating reverse proxy or ingress, or keep it on a trusted network. Don't expose it to the internet.
- **Admin access is full access.** Anyone with the admin password can add servers, read database passwords (Show) and schedule a migration that drops a database.
- **Backups are unencrypted** unless you set [`backup_encryption_key`](#encryption). They are written with mode `0600`. Without a key, protect the backups volume and the S3 bucket like the databases themselves.
- **SQL statements are logged with passwords redacted**, including in dry-run mode.
- Use `sslmode=require` (or stricter) in connection strings when the database isn't on the same host or a trusted network.

### Reporting security issues

Please report vulnerabilities privately through the "Report a vulnerability" button on the repository's Security tab rather than a public issue.

## Building Packages

GitHub Actions automatically builds packages for both x86_64 and arm64 architectures when you push a tag (e.g., `v1.0.0`):

### Automated Package Builds

Push a semantic version tag to trigger the workflow:

```bash
git tag v0.3.0
git push origin v0.3.0
```

The `.github/workflows/packages.yml` workflow will:
1. Build Go binaries for `amd64` and `arm64`
2. Generate Debian packages (`.deb`) using nfpm
3. Generate RPM packages (`.rpm`) using nfpm
4. Create a GitHub Release with all four artifacts attached

### Artifacts

After a tagged release, you'll have:
- `homelab-db-provisioner_0.3.0_amd64.deb`
- `homelab-db-provisioner_0.3.0_arm64.deb`
- `homelab-db-provisioner_0.3.0_x86_64.rpm`
- `homelab-db-provisioner_0.3.0_aarch64.rpm`

### Installation from Package

```bash
# Debian/Ubuntu
sudo dpkg -i homelab-db-provisioner_0.3.0_amd64.deb

# RHEL/CentOS/Fedora
sudo rpm -i homelab-db-provisioner_0.3.0_x86_64.rpm
```

The package installs:
- Binary to `/usr/local/bin/homelab-db-provisioner`
- Systemd service files (oneshot and continuous)
- Example environment config to `/etc/homelab-db-provisioner/env.example`

## Error Handling

The application includes comprehensive error handling:
- Connection retry logic
- Validation of configuration
- Detailed logging of operations
- Continues processing remaining databases if one fails

## Logs

The application provides detailed logging:
- **Backup Summary**: At the beginning of each run, displays a table of all configured backups with server, database, and frequency
- **Connection status**: When connecting to each server
- **User creation/update**: When users are created or passwords updated
- **Database creation/update**: When databases are created or owners changed
- **Backup operations**: When backups are created or pruned
- **Restore operations**: When databases are restored from backups
- **Error messages**: With detailed context

### Example Output

```
========================================
Backup configuration summary:
| server | database | frequency |
|---|---|---|
| Production PostgreSQL | app_db | daily |
| Production PostgreSQL | analytics_db | weekly |
| Production MariaDB | wordpress_db | daily |
No backups configured
========================================
```

## License

MIT License
