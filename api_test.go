package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/kubernetes/fake"
)

func TestAPIListServers_RequiresAuth(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	req := httptest.NewRequest("GET", "/api/servers", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", w.Code)
	}
}

func TestAPIListServers_Success(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	req := httptest.NewRequest("GET", "/api/servers", nil)
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Servers []serverResponse `json:"servers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Servers) != 1 || body.Servers[0].Name != "Test Server" {
		t.Errorf("unexpected servers: %+v", body.Servers)
	}
	if len(body.Servers[0].Databases) != 1 || body.Servers[0].Databases[0].Database != "mydb" {
		t.Errorf("unexpected nested databases: %+v", body.Servers[0].Databases)
	}
}

func TestAPIGetServer_Success(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	req := httptest.NewRequest("GET", "/api/servers/0", nil)
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	var got serverResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Name != "Test Server" {
		t.Errorf("unexpected server: %+v", got)
	}
}

func TestAPIGetServer_NotFound(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	req := httptest.NewRequest("GET", "/api/servers/99", nil)
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestAPICreateServer_Success(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	path := makeTestConfig(t, testConfigJSON)
	h := newAdminHandler(path)

	body := `{"name":"New Server","root_connection_string":"postgres://root:pass@newhost/postgres","dry_run":true}`
	req := httptest.NewRequest("POST", "/api/servers", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", w.Code, w.Body.String())
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Servers) != 2 {
		t.Fatalf("expected 2 servers, got %d", len(cfg.Servers))
	}
	added := cfg.Servers[1]
	if added.Name != "New Server" || !added.DryRun || len(added.Databases) != 0 {
		t.Errorf("unexpected server entry: %+v", added)
	}
}

func TestAPICreateServer_MissingFields(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	body := `{"name":""}`
	req := httptest.NewRequest("POST", "/api/servers", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestAPIUpdateServer_Success(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	path := makeTestConfig(t, testConfigJSON)
	h := newAdminHandler(path)

	body := `{"dry_run":true}`
	req := httptest.NewRequest("PATCH", "/api/servers/0", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Servers[0].DryRun {
		t.Error("expected dry_run true")
	}
	if cfg.Servers[0].Name != "Test Server" {
		t.Errorf("expected name unchanged, got %q", cfg.Servers[0].Name)
	}
}

func TestAPIUpdateServer_NotFound(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	body := `{"dry_run":true}`
	req := httptest.NewRequest("PATCH", "/api/servers/99", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestAPIDeleteServer_Success(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	path := makeTestConfig(t, testConfigJSON)
	h := newAdminHandler(path)

	req := httptest.NewRequest("DELETE", "/api/servers/0", nil)
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d body=%s", w.Code, w.Body.String())
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Servers) != 0 {
		t.Fatalf("expected 0 servers, got %d", len(cfg.Servers))
	}
}

func TestAPIDeleteServer_NotFound(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	req := httptest.NewRequest("DELETE", "/api/servers/99", nil)
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestAPIListDatabases_Success(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	req := httptest.NewRequest("GET", "/api/servers/0/databases", nil)
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Databases []databaseResponse `json:"databases"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Databases) != 1 || body.Databases[0].Database != "mydb" {
		t.Errorf("unexpected databases: %+v", body.Databases)
	}
}

func TestAPIGetDatabase_Success(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	req := httptest.NewRequest("GET", "/api/servers/0/databases/0", nil)
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "mypass") {
		t.Error("response must not contain the password")
	}
	var got databaseResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Database != "mydb" || got.User != "myuser" {
		t.Errorf("unexpected database: %+v", got)
	}
}

func TestAPIGetDatabase_NotFound(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	req := httptest.NewRequest("GET", "/api/servers/0/databases/99", nil)
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestAPICreateDatabase_Success(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	path := makeTestConfig(t, testConfigJSON)
	h := newAdminHandler(path)

	body := `{"database":"newdb","user":"newuser","password":"newpass","permissions":["CONNECT","TEMPORARY"]}`
	req := httptest.NewRequest("POST", "/api/servers/0/databases", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "newpass") {
		t.Error("response must not contain the password")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Servers[0].Databases) != 2 {
		t.Fatalf("expected 2 databases, got %d", len(cfg.Servers[0].Databases))
	}
	added := cfg.Servers[0].Databases[1]
	if added.Database != "newdb" || added.User != "newuser" || added.Password != "newpass" {
		t.Errorf("unexpected database entry: %+v", added)
	}
	if len(added.Permissions) != 2 {
		t.Errorf("unexpected permissions: %v", added.Permissions)
	}
}

func TestAPICreateDatabase_MissingFields(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	body := `{"database":"newdb"}`
	req := httptest.NewRequest("POST", "/api/servers/0/databases", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestAPICreateDatabase_BlankPasswordIsGenerated(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	path := makeTestConfig(t, testConfigJSON)
	h := newAdminHandler(path)

	req := httptest.NewRequest("POST", "/api/servers/0/databases", strings.NewReader(`{"database":"newdb","user":"newuser"}`))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", w.Code, w.Body.String())
	}
	var got struct {
		GeneratedPassword string `json:"generated_password"`
	}
	json.Unmarshal(w.Body.Bytes(), &got)
	var cfg Config
	data, _ := os.ReadFile(path)
	json.Unmarshal(data, &cfg)
	saved := cfg.Servers[0].Databases[1].Password
	if len(saved) != 20 || got.GeneratedPassword != saved {
		t.Fatalf("expected generated password saved and returned once; saved %q, returned %q", saved, got.GeneratedPassword)
	}
}

func TestAPICreateDatabase_K8sModeStartsInSecret(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	path := makeTestConfig(t, testConfigJSON)
	h := newAdminHandler(path)

	secretsManager = &k8sSecretsManager{client: fake.NewSimpleClientset(), namespace: "default"}
	defer func() { secretsManager = nil }()

	post := func(body string) int {
		req := httptest.NewRequest("POST", "/api/servers/0/databases", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.SetBasicAuth("admin", "secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	if code := post(`{"database":"x","user":"x","password":"p"}`); code != http.StatusBadRequest {
		t.Fatalf("password in k8s mode: expected 400, got %d", code)
	}
	if code := post(`{"database":"newdb","user":"newuser","secret_name":"newdb-creds"}`); code != http.StatusCreated {
		t.Fatalf("expected 201, got %d", code)
	}
	if code := post(`{"database":"other","user":"other","secret_name":"newdb-creds"}`); code != http.StatusBadRequest {
		t.Fatalf("secret name already in use: expected 400, got %d", code)
	}
	var cfg Config
	data, _ := os.ReadFile(path)
	json.Unmarshal(data, &cfg)
	if added := cfg.Servers[0].Databases[1]; added.K8sSecret != "newdb-creds" || added.Password != "" {
		t.Errorf("expected new database in Secret newdb-creds, got %+v", added)
	}
}

func TestAPIUpdateDatabase_Success(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	path := makeTestConfig(t, testConfigJSON)
	h := newAdminHandler(path)

	body := `{"password":"rotated","backup":{"enabled":true,"schedule":"weekly","keep_count":4}}`
	req := httptest.NewRequest("PATCH", "/api/servers/0/databases/0", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	got := cfg.Servers[0].Databases[0]
	if got.Password != "rotated" {
		t.Errorf("expected password rotated, got %q", got.Password)
	}
	if got.User != "myuser" {
		t.Errorf("expected user unchanged, got %q", got.User)
	}
	if got.Backup == nil || got.Backup.Schedule != "weekly" || got.Backup.KeepCount != 4 {
		t.Errorf("unexpected backup: %+v", got.Backup)
	}
}

func TestAPIUpdateDatabase_NotFound(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	body := `{"password":"rotated"}`
	req := httptest.NewRequest("PATCH", "/api/servers/0/databases/99", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestAPIDeleteDatabase_Success(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	path := makeTestConfig(t, testConfigJSON)
	h := newAdminHandler(path)

	req := httptest.NewRequest("DELETE", "/api/servers/0/databases/0", nil)
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d body=%s", w.Code, w.Body.String())
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Servers[0].Databases) != 0 {
		t.Fatalf("expected 0 databases, got %d", len(cfg.Servers[0].Databases))
	}
}

func TestAPIDeleteDatabase_NotFound(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	h := newAdminHandler(makeTestConfig(t, testConfigJSON))

	req := httptest.NewRequest("DELETE", "/api/servers/0/databases/99", nil)
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", w.Code)
	}
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	link := filepath.Join(dir, "config.json")
	if err := os.WriteFile(real, []byte("old"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	if err := writeFileAtomic(link, []byte("new")); err != nil {
		t.Fatal(err)
	}

	got, _ := os.ReadFile(real)
	if string(got) != "new" {
		t.Errorf("content = %q", got)
	}
	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("symlink was replaced by a regular file")
	}
	if fi, _ := os.Stat(real); fi.Mode().Perm() != 0640 {
		t.Errorf("mode = %v, want the existing 0640 kept", fi.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("temp file left behind: %v", entries)
	}
}

func TestRedactConnString(t *testing.T) {
	cases := map[string]string{
		"postgres://postgres:s3cret@db:5432/postgres?sslmode=disable": "postgres://postgres:REDACTED@db:5432/postgres?sslmode=disable",
		"mariadb://root:p@ss/w:rd@db:3306/":                           "mariadb://root:REDACTED@db:3306/",
		"mongodb://admin:pw@m1:27017,m2:27017/admin":                  "mongodb://admin:REDACTED@m1:27017,m2:27017/admin",
		"postgres://db:5432/postgres":                                 "postgres://db:5432/postgres",
	}
	for in, want := range cases {
		if got := redactConnString(in); got != want {
			t.Errorf("redactConnString(%q) = %q, want %q", in, got, want)
		}
	}
}

// apiDo sends an authenticated JSON request to a fresh admin handler.
func apiDo(t *testing.T, path, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.SetBasicAuth("admin", "secret")
	w := httptest.NewRecorder()
	newAdminHandler(path).ServeHTTP(w, req)
	return w
}

const apiHardeningConfig = `{"servers":[
  {"name":"Main PG","root_connection_string":"postgres://postgres:s3cret@db:5432/postgres","databases":[{"database":"app","user":"app","password":"pw"}]},
  {"name":"Maria","root_connection_string":"mariadb://root:s3cret@m:3306/","databases":[]}]}`

func TestAPI_NeverReturnsRootPassword(t *testing.T) {
	path := makeTestConfig(t, apiHardeningConfig)
	for _, target := range []string{"/api/servers", "/api/servers/0"} {
		w := apiDo(t, path, "GET", target, "")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "s3cret") {
			t.Errorf("GET %s: code=%d, body leaks the root password: %s", target, w.Code, w.Body.String())
		}
	}
	// Writing the redacted string back must not replace the real password.
	w := apiDo(t, path, "PATCH", "/api/servers/0", `{"root_connection_string":"postgres://postgres:REDACTED@db:5432/postgres"}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("PATCH with placeholder: code=%d, want 400", w.Code)
	}
}

func TestAPI_RejectsUnsafeInput(t *testing.T) {
	path := makeTestConfig(t, apiHardeningConfig)
	cases := []struct{ method, target, body string }{
		{"POST", "/api/servers/0/databases", `{"database":"a\"; DROP DATABASE app; --","user":"u"}`},
		{"POST", "/api/servers/0/databases", `{"database":"../../etc","user":"u"}`},
		{"POST", "/api/servers/0/databases", `{"database":"app","user":"other"}`}, // duplicate
		{"POST", "/api/servers/0/databases", `{"database":"new","user":"u","permissions":["SELECT"]}`},
		{"POST", "/api/servers/1/databases", `{"database":"new","user":"u","permissions":["ALL ON *.* TO x; --"]}`},
		{"PATCH", "/api/servers/0/databases/0", `{"user":"u'; --"}`},
		{"PATCH", "/api/servers/0/databases/0", `{"extensions":["x\"; DROP"]}`},
		{"POST", "/api/servers", `{"name":"main pg","root_connection_string":"postgres://a:b@c/d"}`}, // same slug
		{"PATCH", "/api/servers/1", `{"name":"Main-PG"}`},
		{"PATCH", "/api/servers/1", `{"name":"  "}`},
	}
	before, _ := os.ReadFile(path)
	for _, c := range cases {
		if w := apiDo(t, path, c.method, c.target, c.body); w.Code != http.StatusBadRequest {
			t.Errorf("%s %s %s: code=%d, want 400", c.method, c.target, c.body, w.Code)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Error("a rejected request changed the config file")
	}
	// MariaDB does take table privileges.
	if w := apiDo(t, path, "POST", "/api/servers/1/databases", `{"database":"new","user":"u","password":"p","permissions":["SELECT","CREATE VIEW"]}`); w.Code != http.StatusCreated {
		t.Errorf("valid MariaDB create: code=%d body=%s", w.Code, w.Body.String())
	}
}

func TestHealthz_NoAuth(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	w := httptest.NewRecorder()
	newAdminHandler(makeTestConfig(t, apiHardeningConfig)).ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != http.StatusOK {
		t.Errorf("code=%d, want 200 without credentials", w.Code)
	}
}

func TestAPICreateServer_Deploy(t *testing.T) {
	path := makeTestConfig(t, testConfigJSON)
	w := apiDo(t, path, "POST", "/api/servers",
		`{"name":"MariaDB 11","active":false,"deploy":{"name":"mariadb11","image":"mariadb:11","password":"rootpw","storage":"5Gi"}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", w.Code, w.Body.String())
	}
	var resp serverResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Type != "mariadb" || resp.Active || resp.Deploy == nil || resp.Deploy.Image != "mariadb:11" {
		t.Errorf("unexpected response: %+v", resp)
	}
	if strings.Contains(w.Body.String(), "rootpw") {
		t.Error("response leaks the deploy password")
	}
	cfg, err := loadConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	d := cfg.Servers[1].Deploy
	if d == nil || d.Name != "mariadb11" || d.Password != "rootpw" || cfg.Servers[1].RootConnectionString != "" {
		t.Errorf("deploy block not saved: %+v", cfg.Servers[1])
	}

	// A MariaDB deploy server takes MariaDB permissions before it has a connection string.
	w = apiDo(t, path, "POST", "/api/servers/1/databases",
		`{"database":"wp","user":"wp","password":"pw","permissions":["SELECT","INSERT"]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("add database to deploy server: %d %s", w.Code, w.Body.String())
	}
}

func TestAPICreateServer_DeployRejected(t *testing.T) {
	cases := map[string]string{
		"both":       `{"name":"X","root_connection_string":"postgres://u:p@h/postgres","deploy":{"name":"x","image":"postgres:19"}}`,
		"neither":    `{"name":"X"}`,
		"bad image":  `{"name":"X","deploy":{"name":"x","image":"redis:7"}}`,
		"bad name":   `{"name":"X","deploy":{"name":"Not_DNS","image":"postgres:19"}}`,
		"dup deploy": `{"name":"Y","deploy":{"name":"pg19","image":"postgres:19"}}`,
		"any image":  `{"name":"X","deploy":{"name":"x","image":"attacker.io/evil-postgres:1"}}`,
	}
	for label, body := range cases {
		path := makeTestConfig(t, `{"servers":[{"name":"PG 19","deploy":{"name":"pg19","image":"postgres:19"},"databases":[]}]}`)
		if w := apiDo(t, path, "POST", "/api/servers", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d %s", label, w.Code, w.Body.String())
		}
	}
}

// A deploy name whose leftover Deployment runs another database type is
// refused up front (409), instead of producing a mismatched connection string.
func TestAPICreateServer_DeployNameTaken(t *testing.T) {
	m := &k8sSecretsManager{client: fake.NewClientset(), namespace: "db"}
	if _, err := m.ensureDeployed(context.Background(), DeployConfig{Name: "db1", Image: "postgres:18"}); err != nil {
		t.Fatal(err)
	}
	deployKube = m
	defer func() { deployKube = nil }()

	path := makeTestConfig(t, testConfigJSON)
	w := apiDo(t, path, "POST", "/api/servers", `{"name":"M","deploy":{"name":"db1","image":"mariadb:11"}}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "is taken") {
		t.Fatalf("expected 409 deploy name taken, got %d %s", w.Code, w.Body.String())
	}
	if w := apiDo(t, path, "POST", "/api/servers", `{"name":"P","deploy":{"name":"db1","image":"postgres:19"}}`); w.Code != http.StatusCreated {
		t.Errorf("same type on a leftover deployment: expected 201, got %d %s", w.Code, w.Body.String())
	}
}

func TestAPIMigrateDatabase(t *testing.T) {
	t.Setenv("ADMIN_USER", "admin")
	t.Setenv("ADMIN_PASSWORD", "secret")
	path := makeTestConfig(t, `{"servers":[
		{"name":"old","root_connection_string":"postgres://r:p@old/postgres","databases":[{"database":"app","user":"app","password":"hunter2"}]},
		{"name":"new","root_connection_string":"postgres://r:p@new/postgres","databases":[]},
		{"name":"off","active":false,"root_connection_string":"postgres://r:p@off/postgres","databases":[]}]}`)
	h := newAdminHandler(path)
	for _, pass := range []string{"", "wrong"} {
		req := httptest.NewRequest("POST", "/api/servers/0/databases/0/migrate", strings.NewReader(`{"database":"app","target_server":"new"}`))
		if pass != "" {
			req.SetBasicAuth("admin", pass)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized || readConfig(t, path).Servers[0].Databases[0].Migrate != nil {
			t.Fatalf("password %q: got %d, want 401 and nothing scheduled", pass, w.Code)
		}
	}
	for _, c := range []struct {
		body      string
		want      int
		scheduled bool
	}{
		{`{"database":"other","target_server":"new"}`, http.StatusConflict, false},
		{`{"database":"app","target_server":"nope"}`, http.StatusBadRequest, false},
		{`{"database":"app","target_server":"old"}`, http.StatusBadRequest, false},
		{`{"database":"app","target_server":"off"}`, http.StatusConflict, false},
		{`{"database":"app","target_server":"new","check":true}`, http.StatusOK, false},
		{`{"database":"app","target_server":"new"}`, http.StatusOK, true},
		{`{"database":"app","target_server":"new"}`, http.StatusConflict, true}, // already pending
	} {
		req := httptest.NewRequest("POST", "/api/servers/0/databases/0/migrate", strings.NewReader(c.body))
		req.SetBasicAuth("admin", "secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != c.want || strings.Contains(w.Body.String(), "hunter2") {
			t.Errorf("%s: got %d %s, want %d", c.body, w.Code, w.Body.String(), c.want)
		}
		m := readConfig(t, path).Servers[0].Databases[0].Migrate
		if (m != nil) != c.scheduled || (m != nil && (!m.LiveOnly || m.ConfirmDrop || m.TargetServer != "new")) {
			t.Errorf("%s: migrate = %+v", c.body, m)
		}
	}
}
