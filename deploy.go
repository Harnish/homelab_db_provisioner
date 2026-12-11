package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"net/url"
	"os"
	"path"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

// DeployConfig asks the provisioner to run the database server itself: a
// Deployment, Service, PVC and root-password Secret named Name, in the
// provisioner's own namespace. The server's root_connection_string is then
// derived and written back to the config.
type DeployConfig struct {
	Name     string `json:"name"`                // Kubernetes name (DNS-1035 label) of the Deployment/Service
	Image    string `json:"image"`               // e.g. postgres:18, mariadb:11, mongo:8
	Password string `json:"password,omitempty"`  // root password; empty = generate one
	Storage  string `json:"storage,omitempty"`   // PVC size, default 5Gi
	DataPath string `json:"data_path,omitempty"` // host directory for the data (hostPath PV); empty = default storage class
}

// imageSpec is what differs between database images.
type imageSpec struct {
	scheme, user, path, query string
	port                      int32
	mount                     string
	env                       func(pw corev1.EnvVarSource) []corev1.EnvVar
}

func imageSpecFor(image string) (imageSpec, error) {
	repo, _, _ := strings.Cut(image, "@")
	base := path.Base(repo)
	if i := strings.Index(base, ":"); i >= 0 {
		base = base[:i]
	}
	switch {
	case strings.Contains(base, "postgres") || strings.Contains(base, "postgis"):
		// Mount the parent of PGDATA: works for postgres 18+ (PGDATA under
		// /var/lib/postgresql/18) and older (/var/lib/postgresql/data), and
		// keeps a volume's lost+found out of PGDATA.
		return imageSpec{scheme: "postgres", user: "postgres", path: "/postgres", query: "sslmode=disable",
			port: 5432, mount: "/var/lib/postgresql",
			env: func(pw corev1.EnvVarSource) []corev1.EnvVar {
				return []corev1.EnvVar{{Name: "POSTGRES_PASSWORD", ValueFrom: &pw}}
			}}, nil
	case strings.Contains(base, "mariadb") || strings.Contains(base, "mysql"):
		return imageSpec{scheme: "mariadb", user: "root", path: "/",
			port: 3306, mount: "/var/lib/mysql",
			env: func(pw corev1.EnvVarSource) []corev1.EnvVar {
				return []corev1.EnvVar{{Name: "MYSQL_ROOT_PASSWORD", ValueFrom: &pw}} // mariadb images accept MYSQL_* too
			}}, nil
	case strings.Contains(base, "mongo"):
		return imageSpec{scheme: "mongodb", user: "root", path: "/",
			port: 27017, mount: "/data/db",
			env: func(pw corev1.EnvVarSource) []corev1.EnvVar {
				return []corev1.EnvVar{
					{Name: "MONGO_INITDB_ROOT_USERNAME", Value: "root"},
					{Name: "MONGO_INITDB_ROOT_PASSWORD", ValueFrom: &pw},
				}
			}}, nil
	}
	return imageSpec{}, fmt.Errorf("can't tell the database type of image %q (want a postgres, postgis, mariadb, mysql or mongo image)", image)
}

// urlSafe reports whether pw can sit in a connection string unescaped. The
// MariaDB parser doesn't percent-decode, so escaped passwords would break it.
func urlSafe(pw string) bool {
	return url.UserPassword("u", pw).String() == "u:"+pw
}

// deployPass makes sure every server with a deploy block is running, and
// fills in its root_connection_string (here and in the config file).
func deployPass(config *Config) {
	for i := range config.Servers {
		s := &config.Servers[i]
		if s.Deploy == nil || !s.IsActive() {
			continue
		}
		if s.DryRun {
			log.Printf("[DRY RUN] deploy: would make sure %s (%s) is deployed", s.Deploy.Name, s.Deploy.Image)
			continue
		}
		kube, err := deployClient()
		if err != nil {
			log.Printf("deploy: %s: %v", s.Name, err)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		connStr, err := kube.ensureDeployed(ctx, *s.Deploy)
		cancel()
		if err != nil {
			log.Printf("deploy: %s: %v", s.Name, err)
			continue
		}
		if connStr != s.RootConnectionString {
			s.RootConnectionString = connStr
			persistRootConnString(getConfigPath(), s.Name, connStr)
		}
	}
}

// deployKube is the client for deploys when USE_KUBERNETES_SECRETS is off.
// It's kept apart from secretsManager so turning on deploys doesn't turn on
// Secrets mode. Only processConfig's goroutine uses it.
var deployKube *k8sSecretsManager

func deployClient() (*k8sSecretsManager, error) {
	if secretsManager != nil {
		return secretsManager, nil
	}
	if deployKube == nil {
		m, err := newInClusterManager()
		if err != nil {
			return nil, fmt.Errorf("deploy needs to run inside a Kubernetes pod: %w", err)
		}
		deployKube = m
	}
	return deployKube, nil
}

// ensureDeployed creates whatever of d's Secret, PVC, Deployment and Service
// is missing, and returns the root connection string. Existing objects are
// left alone; one with d's name that this provisioner didn't create is an
// error, so a deploy block can't take over another app.
func (m *k8sSecretsManager) ensureDeployed(ctx context.Context, d DeployConfig) (string, error) {
	if err := checkDeploy(d); err != nil {
		return "", err
	}
	if err := m.checkDeployReuse(ctx, d); err != nil {
		return "", err
	}
	spec, _ := imageSpecFor(d.Image)
	size, _ := resource.ParseQuantity(storageOrDefault(d.Storage))

	secretName := d.Name + "-root"
	secret, err := m.managedSecret(ctx, secretName)
	if err != nil {
		return "", err
	}
	var password string
	if secret != nil {
		password = string(secret.Data["password"])
		if password == "" {
			return "", fmt.Errorf("secret %s has no password key", secretName)
		}
		if d.Password != "" && d.Password != password {
			// The image only reads the password when it initializes the volume.
			log.Printf("deploy: %s: config password differs from secret %s; keeping the secret's (the database already uses it)", d.Name, secretName)
		}
	} else {
		password = d.Password
		if password == "" {
			password = rand.Text()
		}
		if err := m.createSecret(ctx, secretName, map[string][]byte{"password": []byte(password)}); err != nil {
			return "", err
		}
		log.Printf("deploy: created secret %s", secretName)
	}

	labels := map[string]string{"app.kubernetes.io/name": d.Name, k8sManagedByLabel: k8sManagedByValue}
	selector := map[string]string{"app.kubernetes.io/name": d.Name}
	meta := metav1.ObjectMeta{Name: d.Name, Namespace: m.namespace, Labels: labels}
	pw := corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: secretName}, Key: "password"}}

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: meta,
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: size}},
		},
	}
	if d.DataPath != "" {
		// A PV pre-bound to this claim, with no storage class on either side
		// so the cluster's default provisioner doesn't step in. PVs are
		// cluster-wide, hence the namespace in the name.
		pvName := m.namespace + "-" + d.Name
		noClass := ""
		pvc.Spec.StorageClassName = &noClass
		pvc.Spec.VolumeName = pvName
		dirOrCreate := corev1.HostPathDirectoryOrCreate
		pvs := m.client.CoreV1().PersistentVolumes()
		if err := ensureObject(ctx, "pv", pvName, pvs.Get, pvs.Create, &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: pvName, Labels: labels},
			Spec: corev1.PersistentVolumeSpec{
				Capacity:                      corev1.ResourceList{corev1.ResourceStorage: size},
				AccessModes:                   []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
				ClaimRef:                      &corev1.ObjectReference{Namespace: m.namespace, Name: d.Name},
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					HostPath: &corev1.HostPathVolumeSource{Path: d.DataPath, Type: &dirOrCreate}},
			},
		}); err != nil {
			return "", err
		}
	}
	pvcs := m.client.CoreV1().PersistentVolumeClaims(m.namespace)
	if err := ensureObject(ctx, "pvc", d.Name, pvcs.Get, pvcs.Create, pvc); err != nil {
		return "", err
	}

	one := int32(1)
	deployments := m.client.AppsV1().Deployments(m.namespace)
	if err := ensureObject(ctx, "deployment", d.Name, deployments.Get, deployments.Create, &appsv1.Deployment{
		ObjectMeta: meta,
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			Selector: &metav1.LabelSelector{MatchLabels: selector},
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}, // RWO volume: never two pods
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:         "database",
						Image:        d.Image,
						Ports:        []corev1.ContainerPort{{Name: "db", ContainerPort: spec.port}},
						Env:          spec.env(pw),
						VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: spec.mount}},
						ReadinessProbe: &corev1.Probe{
							ProbeHandler:  corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("db")}},
							PeriodSeconds: 10,
						},
					}},
					Volumes: []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: d.Name}}}},
				},
			},
		},
	}); err != nil {
		return "", err
	}

	services := m.client.CoreV1().Services(m.namespace)
	if err := ensureObject(ctx, "service", d.Name, services.Get, services.Create, &corev1.Service{
		ObjectMeta: meta,
		Spec: corev1.ServiceSpec{
			Selector: selector,
			Ports:    []corev1.ServicePort{{Name: "db", Port: spec.port, TargetPort: intstr.FromString("db")}},
		},
	}); err != nil {
		return "", err
	}

	u := url.URL{
		Scheme:   spec.scheme,
		User:     url.UserPassword(spec.user, password),
		Host:     fmt.Sprintf("%s.%s.svc:%d", d.Name, m.namespace, spec.port),
		Path:     spec.path,
		RawQuery: spec.query,
	}
	return u.String(), nil
}

// checkDeployReuse refuses d when a Deployment named d.Name, left by a server
// since removed from the config, runs another type of database. Existing
// objects are never changed, so d would get a connection string (scheme,
// port, user) that doesn't match what actually runs. A different image of
// the same type is fine: upgrading with kubectl set image is expected.
func (m *k8sSecretsManager) checkDeployReuse(ctx context.Context, d DeployConfig) error {
	existing, err := m.client.AppsV1().Deployments(m.namespace).Get(ctx, d.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get deployment %s: %w", d.Name, err)
	}
	if existing.Labels[k8sManagedByLabel] != k8sManagedByValue {
		return nil // ensureObject refuses it with its own message
	}
	want, err := imageSpecFor(d.Image)
	if err != nil {
		return err
	}
	for _, c := range existing.Spec.Template.Spec.Containers {
		if have, err := imageSpecFor(c.Image); c.Name == "database" && (err != nil || have.scheme != want.scheme) {
			return fmt.Errorf("deploy name %s is taken: deployment %s already runs %s, which isn't a %s server (probably left by a removed server). "+
				"Delete its deployment, service, pvc and secret %s-root with kubectl, or choose another deploy name", d.Name, d.Name, c.Image, want.scheme, d.Name)
		}
	}
	return nil
}

// checkDeployName runs checkDeployReuse when the provisioner can reach the
// cluster, so the admin UI and API refuse a taken name up front. Outside a
// cluster it passes; deployPass will report the problem instead.
func checkDeployName(d DeployConfig) error {
	kube, err := deployClient()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return kube.checkDeployReuse(ctx, d)
}

// officialImage reports whether image is a Docker Hub official image
// ("postgres:19", "docker.io/library/postgres:19").
func officialImage(image string) bool {
	repo := imageRepo(image)
	for _, p := range []string{"docker.io/", "index.docker.io/"} {
		repo = strings.TrimPrefix(repo, p)
	}
	repo = strings.TrimPrefix(repo, "library/")
	return !strings.Contains(repo, "/")
}

// imageRepo strips the tag and digest from an image reference. A ':' before
// the last '/' is a registry port, not a tag.
func imageRepo(image string) string {
	ref, _, _ := strings.Cut(image, "@")
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref
}

// checkDeployImage limits deploys to Docker Hub official images plus the
// repositories listed in DEPLOY_ALLOWED_IMAGES (comma-separated; an entry
// matches that repository or, ending in "/", everything under it). A deploy
// runs the image with a root password in the provisioner's namespace, so
// anyone who can edit the config or reach the admin API must not be able to
// pick an arbitrary image.
func checkDeployImage(image string) error {
	if officialImage(image) {
		return nil
	}
	repo := imageRepo(image)
	for _, p := range strings.Split(os.Getenv("DEPLOY_ALLOWED_IMAGES"), ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if repo == p || (strings.HasSuffix(p, "/") && strings.HasPrefix(repo, p)) {
			return nil
		}
	}
	return fmt.Errorf("image %q isn't a Docker Hub official image; add its repository to DEPLOY_ALLOWED_IMAGES to allow it", image)
}

func storageOrDefault(s string) string {
	if s == "" {
		return "5Gi"
	}
	return s
}

// checkDeploy validates a deploy block. Used by ensureDeployed and by the
// admin UI before it saves one.
func checkDeploy(d DeployConfig) error {
	if errs := validation.IsDNS1035Label(d.Name); len(errs) > 0 {
		return fmt.Errorf("invalid deploy name %q: %s", d.Name, strings.Join(errs, "; "))
	}
	if _, err := imageSpecFor(d.Image); err != nil {
		return err
	}
	if err := checkDeployImage(d.Image); err != nil {
		return err
	}
	if _, err := resource.ParseQuantity(storageOrDefault(d.Storage)); err != nil {
		return fmt.Errorf("invalid storage %q: %w", d.Storage, err)
	}
	if d.Password != "" && !urlSafe(d.Password) {
		return fmt.Errorf("deploy password for %s has characters that need URL escaping; use letters, digits and - . _ ~ $ & + , ; =", d.Name)
	}
	if d.DataPath != "" {
		return checkDataPath(d.DataPath)
	}
	return nil
}

// checkDataPath keeps hostPath PVs under DEPLOY_DATA_ROOT, so a config entry
// can't mount / or a system directory into a pod. Unset = data_path refused.
func checkDataPath(p string) error {
	root := os.Getenv("DEPLOY_DATA_ROOT")
	if root == "" {
		return fmt.Errorf("data_path %q needs DEPLOY_DATA_ROOT set to the directory data paths must be under", p)
	}
	root = path.Clean(root)
	if !path.IsAbs(root) || root == "/" {
		return fmt.Errorf("DEPLOY_DATA_ROOT %q must be an absolute directory other than /", root)
	}
	if !path.IsAbs(p) || path.Clean(p) != p || !strings.HasPrefix(p, root+"/") {
		return fmt.Errorf("data_path %q must be a clean absolute path under %s", p, root)
	}
	return nil
}

// ensureObject creates obj unless an object named name already exists, which
// must then carry the managed-by label.
func ensureObject[T metav1.Object](ctx context.Context, kind, name string,
	get func(context.Context, string, metav1.GetOptions) (T, error),
	create func(context.Context, T, metav1.CreateOptions) (T, error),
	obj T) error {
	existing, err := get(ctx, name, metav1.GetOptions{})
	if err == nil {
		if existing.GetLabels()[k8sManagedByLabel] != k8sManagedByValue {
			return fmt.Errorf("%s %s exists but isn't managed by %s; choose another deploy name", kind, name, k8sManagedByValue)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get %s %s: %w", kind, name, err)
	}
	if _, err := create(ctx, obj, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create %s %s: %w", kind, name, err)
	}
	log.Printf("deploy: created %s %s", kind, name)
	return nil
}

// persistRootConnString records a deployed server's connection string, so
// backups, migrations and the admin UI (which read the file) can reach it.
func persistRootConnString(configPath, serverName, connStr string) {
	configMu.Lock()
	defer configMu.Unlock()
	cfg, err := loadConfigFile(configPath)
	if err != nil {
		log.Printf("deploy: persist read %s: %v", configPath, err)
		return
	}
	for i := range cfg.Servers {
		if cfg.Servers[i].Name == serverName && cfg.Servers[i].Deploy != nil {
			cfg.Servers[i].RootConnectionString = connStr
			if err := saveConfigFile(configPath, cfg); err != nil {
				log.Printf("deploy: persist write: %v", err)
			}
			return
		}
	}
	log.Printf("deploy: server %s no longer in config, connection string not recorded", serverName)
}
