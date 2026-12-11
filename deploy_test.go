package main

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestEnsureDeployed(t *testing.T) {
	ctx := context.Background()
	m := &k8sSecretsManager{client: fake.NewClientset(), namespace: "db"}

	// Generated password: everything gets created, conn string is usable.
	conn, err := m.ensureDeployed(ctx, DeployConfig{Name: "pg18", Image: "docker.io/library/postgres:18-alpine"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(conn, "postgres://postgres:") || !strings.HasSuffix(conn, "@pg18.db.svc:5432/postgres?sslmode=disable") {
		t.Errorf("conn = %q", conn)
	}
	dep, err := m.client.AppsV1().Deployments("db").Get(ctx, "pg18", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if env := dep.Spec.Template.Spec.Containers[0].Env[0]; env.Name != "POSTGRES_PASSWORD" || env.ValueFrom.SecretKeyRef.Name != "pg18-root" {
		t.Errorf("env = %+v", env)
	}
	for _, get := range []func() error{
		func() error {
			_, err := m.client.CoreV1().Services("db").Get(ctx, "pg18", metav1.GetOptions{})
			return err
		},
		func() error {
			_, err := m.client.CoreV1().PersistentVolumeClaims("db").Get(ctx, "pg18", metav1.GetOptions{})
			return err
		},
	} {
		if err := get(); err != nil {
			t.Error(err)
		}
	}

	// Second pass is idempotent and keeps the secret's password, even if the
	// config now names another one.
	again, err := m.ensureDeployed(ctx, DeployConfig{Name: "pg18", Image: "postgres:18", Password: "other"})
	if err != nil || again != conn {
		t.Errorf("second pass = %q, %v; want %q", again, err, conn)
	}

	// Specified password, MariaDB.
	conn, err = m.ensureDeployed(ctx, DeployConfig{Name: "maria", Image: "mariadb:11", Password: "s3cret$pw"})
	if err != nil || conn != "mariadb://root:s3cret$pw@maria.db.svc:3306/" {
		t.Errorf("mariadb conn = %q, %v", conn, err)
	}

	// data_path needs DEPLOY_DATA_ROOT and must be under it.
	if _, err := m.ensureDeployed(ctx, DeployConfig{Name: "noroot", Image: "postgres:18", DataPath: "/disks/Data1/pg"}); err == nil {
		t.Error("want error for data_path without DEPLOY_DATA_ROOT")
	}
	t.Setenv("DEPLOY_DATA_ROOT", "/disks")
	for _, bad := range []string{"/", "/etc", "/disks", "/disksX/pg", "/disks/../etc", "data/pg"} {
		if err := checkDataPath(bad); err == nil {
			t.Errorf("checkDataPath(%q) = nil, want error", bad)
		}
	}

	// data_path: a hostPath PV pre-bound to the claim, no storage class.
	if _, err := m.ensureDeployed(ctx, DeployConfig{Name: "pgdata", Image: "postgres:18", DataPath: "/disks/Data1/pg"}); err != nil {
		t.Fatal(err)
	}
	pv, err := m.client.CoreV1().PersistentVolumes().Get(ctx, "db-pgdata", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pv.Spec.HostPath.Path != "/disks/Data1/pg" || pv.Spec.ClaimRef.Name != "pgdata" || pv.Spec.ClaimRef.Namespace != "db" {
		t.Errorf("pv = %+v", pv.Spec)
	}
	claim, _ := m.client.CoreV1().PersistentVolumeClaims("db").Get(ctx, "pgdata", metav1.GetOptions{})
	if claim.Spec.VolumeName != "db-pgdata" || claim.Spec.StorageClassName == nil || *claim.Spec.StorageClassName != "" {
		t.Errorf("pvc = %+v", claim.Spec)
	}

	// Passwords that need escaping are refused.
	if _, err := m.ensureDeployed(ctx, DeployConfig{Name: "mongo", Image: "mongo:8", Password: "a!b#c"}); err == nil {
		t.Error("want error for password needing URL escaping")
	}

	// A Deployment we didn't create is never taken over.
	m.client.AppsV1().Deployments("db").Create(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "theirs", Namespace: "db"}}, metav1.CreateOptions{})
	if _, err := m.ensureDeployed(ctx, DeployConfig{Name: "theirs", Image: "mongo:8"}); err == nil || !strings.Contains(err.Error(), "isn't managed") {
		t.Errorf("unmanaged deployment: err = %v", err)
	}

	if _, err := m.ensureDeployed(ctx, DeployConfig{Name: "x", Image: "redis:7"}); err == nil {
		t.Error("want error for unknown image")
	}
}

func TestCheckDeployImage(t *testing.T) {
	for image, ok := range map[string]bool{
		"postgres:19":                           true,
		"docker.io/library/postgres:19":         true,
		"index.docker.io/library/mongo:8":       true,
		"mariadb@sha256:abc":                    true,
		"postgis/postgis:17-3.5":                false,
		"attacker.io/evil-postgres:1":           false,
		"docker.io/evil/postgres:1":             false,
		"registry.example.com:5000/postgres:19": false,
	} {
		if err := checkDeployImage(image); (err == nil) != ok {
			t.Errorf("%s: err=%v, want allowed=%v", image, err, ok)
		}
	}
	t.Setenv("DEPLOY_ALLOWED_IMAGES", "postgis/postgis, registry.example.com:5000/")
	for image, ok := range map[string]bool{
		"postgis/postgis:17-3.5":                true,
		"postgis/postgis-evil:1":                false,
		"registry.example.com:5000/postgres:19": true,
		"registry.example.com/postgres:19":      false,
	} {
		if err := checkDeployImage(image); (err == nil) != ok {
			t.Errorf("with allowlist, %s: err=%v, want allowed=%v", image, err, ok)
		}
	}
}

// Reusing a deploy name left by a removed server: same database type keeps
// working, another type is refused instead of getting a wrong connection string.
func TestEnsureDeployed_ReusedNameOtherType(t *testing.T) {
	ctx := context.Background()
	m := &k8sSecretsManager{client: fake.NewClientset(), namespace: "db"}
	if _, err := m.ensureDeployed(ctx, DeployConfig{Name: "db1", Image: "postgres:18"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ensureDeployed(ctx, DeployConfig{Name: "db1", Image: "mariadb:11"}); err == nil || !strings.Contains(err.Error(), "is taken") {
		t.Errorf("other type on a leftover deployment: err=%v, want deploy name taken", err)
	}
	conn, err := m.ensureDeployed(ctx, DeployConfig{Name: "db1", Image: "postgres:19"})
	if err != nil || !strings.HasPrefix(conn, "postgres://") {
		t.Errorf("same type: conn=%q err=%v", conn, err)
	}
}

// config-deploy.json is the documented starting point for deploying servers;
// keep it loadable and every deploy block valid.
func TestConfigDeployExample(t *testing.T) {
	t.Setenv("CONFIG_PATH", "config-deploy.json")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]DBType{"postgres:19": PostgreSQL, "mariadb:11": MariaDB, "mongo:8": MongoDB}
	for _, s := range cfg.Servers {
		if s.Deploy == nil || s.RootConnectionString != "" {
			t.Errorf("%s: want a deploy block and no connection string", s.Name)
			continue
		}
		if err := checkDeploy(*s.Deploy); err != nil {
			t.Errorf("%s: %v", s.Name, err)
		}
		spec, err := imageSpecFor(s.Deploy.Image)
		dbType := detectDBType(spec.scheme + "://")
		if err != nil || dbType != want[s.Deploy.Image] {
			t.Errorf("%s: image %s maps to %q, %v", s.Name, s.Deploy.Image, spec.scheme, err)
		}
		for _, db := range s.Databases {
			if err := validateDatabaseConfig(dbType, db); err != nil {
				t.Errorf("%s/%s: %v", s.Name, db.Database, err)
			}
		}
	}
	if len(cfg.Servers) != 3 || !cfg.Servers[0].IsActive() || cfg.Servers[1].IsActive() || cfg.Servers[2].IsActive() {
		t.Error("want postgres active, mariadb and mongo listed but inactive")
	}
}
