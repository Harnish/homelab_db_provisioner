package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// defaultSecretName is the Secret name offered when a database is first put
// in a Secret. The chosen name is then stored in DatabaseConfig.K8sSecret, so
// renaming the server or moving the entry to another server keeps it.
func defaultSecretName(database string) string {
	return slugify(database) + "-credentials"
}

// claimSecretName validates requested (blank means the default for database)
// and checks no other live config entry already uses it. Migrated-away
// tombstones don't count: their entry on the target server shares the Secret.
func claimSecretName(cfg *Config, requested, database string) (string, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		name = defaultSecretName(database)
	}
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return "", fmt.Errorf("invalid secret name %q: %s", name, strings.Join(errs, "; "))
	}
	for _, s := range cfg.Servers {
		for _, d := range s.Databases {
			if d.K8sSecret == name && (d.Migrate == nil || !d.Migrate.Completed) {
				return "", fmt.Errorf("secret name %q is already used by %s/%s", name, s.Name, d.Database)
			}
		}
	}
	return name, nil
}

// buildConnectString rebuilds rootConnStr with db's own credentials and
// database name, keeping the original scheme/host/port. Works for
// postgres://, mariadb://, mysql://, and mongodb:// alike since they're all
// plain URLs at this level (the driver-specific DSN conversion in
// processConfig happens separately, only for the actual driver connection).
func buildConnectString(rootConnStr string, db DatabaseConfig, password string) (string, error) {
	u, err := url.Parse(rootConnStr)
	if err != nil {
		return "", fmt.Errorf("parse root connection string: %w", err)
	}
	u.User = url.UserPassword(db.User, password)
	u.Path = "/" + db.Database
	return u.String(), nil
}

// k8sSecretsManager reconciles per-database passwords against Kubernetes Secrets.
// client is kubernetes.Interface (not *kubernetes.Clientset) so tests can inject a fake clientset.
type k8sSecretsManager struct {
	client    kubernetes.Interface
	namespace string
}

// secretsManager is nil unless USE_KUBERNETES_SECRETS=true.
var secretsManager *k8sSecretsManager

const (
	k8sManagedByLabel = "app.kubernetes.io/managed-by"
	k8sManagedByValue = "homelab-db-provisioner"
)

// managedSecret fetches a Secret, or returns nil if it doesn't exist. It
// refuses a Secret this provisioner didn't create, so a name like
// "app-credentials" can't take over another app's Secret in the namespace.
func (m *k8sSecretsManager) managedSecret(ctx context.Context, name string) (*corev1.Secret, error) {
	secret, err := m.client.CoreV1().Secrets(m.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get secret %s: %w", name, err)
	}
	if secret.Labels[k8sManagedByLabel] != k8sManagedByValue {
		return nil, fmt.Errorf("secret %s exists but isn't managed by %s; choose another name", name, k8sManagedByValue)
	}
	return secret, nil
}

func (m *k8sSecretsManager) createSecret(ctx context.Context, name string, data map[string][]byte) error {
	newSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: m.namespace,
			Labels:    map[string]string{k8sManagedByLabel: k8sManagedByValue},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	if _, err := m.client.CoreV1().Secrets(m.namespace).Create(ctx, newSecret, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create secret %s: %w", name, err)
	}
	return nil
}

// secretData is the Secret contents for db with the given password.
func secretData(rootConnStr string, db DatabaseConfig, password string) (map[string][]byte, error) {
	data := map[string][]byte{"password": []byte(password)}
	if db.RequiresConnectString {
		connStr, err := buildConnectString(rootConnStr, db, password)
		if err != nil {
			return nil, fmt.Errorf("build connection string for %s: %w", db.K8sSecret, err)
		}
		data["connection_string"] = []byte(connStr)
	}
	return data, nil
}

// reconcilePassword returns db's live password from its Secret (db.K8sSecret),
// creating the Secret if it's missing. A new Secret is seeded from the config
// password when there is one, so moving a database doesn't rotate it.
func (m *k8sSecretsManager) reconcilePassword(ctx context.Context, rootConnStr string, db DatabaseConfig) (string, error) {
	name := db.K8sSecret
	secret, err := m.managedSecret(ctx, name)
	if err != nil {
		return "", err
	}
	if secret != nil {
		pw, ok := secret.Data["password"]
		if !ok || len(pw) == 0 {
			return "", fmt.Errorf("secret %s exists but has no password key", name)
		}
		if db.RequiresConnectString {
			// Rewritten whenever it differs, not just when missing: after a
			// migration the entry moves to the new server, and the app must
			// follow it there.
			connStr, err := buildConnectString(rootConnStr, db, string(pw))
			if err != nil {
				return "", fmt.Errorf("build connection string for %s: %w", name, err)
			}
			if old := secret.Data["connection_string"]; !bytes.Equal(old, []byte(connStr)) {
				secret = secret.DeepCopy()
				secret.Data["connection_string"] = []byte(connStr)
				delete(secret.StringData, "connection_string")
				if _, err := m.client.CoreV1().Secrets(m.namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
					return "", fmt.Errorf("update secret %s with connection_string: %w", name, err)
				}
				verb := "updated"
				if len(old) == 0 {
					verb = "added"
				}
				log.Printf("k8s-secrets: %s connection_string in secret %s", verb, name)
			}
		}
		return string(pw), nil
	}

	password := db.Password
	if password == "" {
		if password, err = generatePassword(); err != nil {
			return "", fmt.Errorf("generate password: %w", err)
		}
	}
	data, err := secretData(rootConnStr, db, password)
	if err != nil {
		return "", err
	}
	if err := m.createSecret(ctx, name, data); err != nil {
		return "", err
	}
	log.Printf("k8s-secrets: created secret %s", name)
	return password, nil
}

// applyK8sPassword fills db.Password from its Secret when db.K8sSecret is set.
// Databases without it keep their config password and never touch Kubernetes.
func applyK8sPassword(ctx context.Context, rootConnStr string, db DatabaseConfig) (DatabaseConfig, error) {
	if db.K8sSecret == "" {
		if db.MirrorSecret != "" && secretsManager != nil {
			if err := secretsManager.mirrorPassword(ctx, rootConnStr, db); err != nil {
				return db, err
			}
		}
		return db, nil
	}
	if secretsManager == nil {
		if db.Password == "" {
			return db, fmt.Errorf("k8s_secret is set but USE_KUBERNETES_SECRETS is off; refusing to provision %s with an empty password", db.Database)
		}
		return db, nil
	}
	password, err := secretsManager.reconcilePassword(ctx, rootConnStr, db)
	if err != nil {
		return db, err
	}
	db.Password = password
	return db, nil
}

// mirrorPassword publishes db's config password to db.MirrorSecret. The config
// stays the source of truth, so the Secret is rewritten whenever it drifts.
// Used while migrating apps onto Secrets; set k8s_secret later to cut over.
func (m *k8sSecretsManager) mirrorPassword(ctx context.Context, rootConnStr string, db DatabaseConfig) error {
	if db.Password == "" {
		return fmt.Errorf("mirror_secret %s: %s has no config password to mirror", db.MirrorSecret, db.Database)
	}
	db.K8sSecret = db.MirrorSecret // secretData error text only
	data, err := secretData(rootConnStr, db, db.Password)
	if err != nil {
		return err
	}
	secret, err := m.managedSecret(ctx, db.MirrorSecret)
	if err != nil {
		return err
	}
	if secret == nil {
		if err := m.createSecret(ctx, db.MirrorSecret, data); err != nil {
			return err
		}
		log.Printf("k8s-secrets: created mirror secret %s", db.MirrorSecret)
		return nil
	}
	same := true
	for k, v := range data {
		if !bytes.Equal(secret.Data[k], v) {
			same = false
		}
	}
	if same {
		return nil
	}
	secret = secret.DeepCopy()
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	for k, v := range data {
		secret.Data[k] = v
		delete(secret.StringData, k)
	}
	if _, err := m.client.CoreV1().Secrets(m.namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update mirror secret %s: %w", db.MirrorSecret, err)
	}
	log.Printf("k8s-secrets: updated mirror secret %s", db.MirrorSecret)
	return nil
}

func (m *k8sSecretsManager) rotateSecret(ctx context.Context, rootConnStr string, db DatabaseConfig) (string, error) {
	name := db.K8sSecret
	if name == "" {
		return "", fmt.Errorf("%s is not stored in a Kubernetes Secret", db.Database)
	}
	password, err := generatePassword()
	if err != nil {
		return "", fmt.Errorf("generate password: %w", err)
	}
	data, err := secretData(rootConnStr, db, password)
	if err != nil {
		return "", err
	}

	secret, err := m.managedSecret(ctx, name)
	if err != nil {
		return "", err
	}
	if secret == nil {
		if err := m.createSecret(ctx, name, data); err != nil {
			return "", err
		}
		log.Printf("k8s-secrets: created secret %s during rotate", name)
		return password, nil
	}

	secret = secret.DeepCopy()
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	for k, v := range data {
		secret.Data[k] = v
		delete(secret.StringData, k)
	}
	if _, err := m.client.CoreV1().Secrets(m.namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return "", fmt.Errorf("update secret %s: %w", name, err)
	}
	log.Printf("k8s-secrets: rotated secret %s", name)
	return password, nil
}

const serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

func readNamespaceFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read namespace file %s: %w", path, err)
	}
	ns := strings.TrimSpace(string(data))
	if ns == "" {
		return "", fmt.Errorf("namespace file %s is empty", path)
	}
	return ns, nil
}

// initK8sSecretsManager builds a k8sSecretsManager from in-cluster config.
// USE_KUBERNETES_SECRETS only works inside a Kubernetes pod: it fails fast
// (log.Fatal) rather than let the provisioner run with unmanaged passwords.
func initK8sSecretsManager() *k8sSecretsManager {
	m, err := newInClusterManager()
	if err != nil {
		log.Fatalf("USE_KUBERNETES_SECRETS=true: %v", err)
	}
	log.Printf("k8s-secrets: enabled, namespace=%s", m.namespace)
	return m
}

func newInClusterManager() (*k8sSecretsManager, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("not running inside a Kubernetes pod: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes client: %w", err)
	}
	namespace, err := readNamespaceFile(serviceAccountNamespaceFile)
	if err != nil {
		return nil, fmt.Errorf("determine Kubernetes namespace: %w", err)
	}
	return &k8sSecretsManager{client: clientset, namespace: namespace}, nil
}
