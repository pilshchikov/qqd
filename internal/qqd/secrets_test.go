package qqd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const secretsTestConfig = `
name = "demo"
secrets {
  aws { region = "us-west-2", prefix = "demo/" }
  gcp { project = "proj", prefix = "demo-" }
  sources {
    api-token = "op://Vault/demo api/credential"
    pg-password = "generate:24"
  }
}
services {
  db {
    image = "docker.io/library/postgres:18"
    secrets { POSTGRES_PASSWORD = "pg-password" }
  }
  server {
    image = "docker.io/library/busybox:1"
    depends_on = ["db"]
    volumes = ["/data/x:/x"]
    secrets { API_TOKEN = "api-token", DB_PASSWORD = "pg-password" }
  }
}
targets {
  main  { host = "10.0.0.1", user = "u", secret_store = "aws" }
  files { host = "10.0.0.2", user = "u", secret_store = "gcp", services = ["db"] }
}
`

func loadSecretsTestConfig(t *testing.T, text string) (ProjectConfig, error) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "qd.conf")
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return loadProjectConfig([]string{p}, dir)
}

func TestSecretsConfigDecode(t *testing.T) {
	cfg, err := loadSecretsTestConfig(t, secretsTestConfig)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Secrets.AWS.Prefix != "demo/" || cfg.Secrets.GCP.Project != "proj" {
		t.Fatalf("stores not decoded: %+v", cfg.Secrets)
	}
	if cfg.Services["server"].Secrets["API_TOKEN"] != "api-token" {
		t.Fatalf("service secrets not decoded: %+v", cfg.Services["server"].Secrets)
	}
	if cfg.Targets["files"].SecretStore != "gcp" {
		t.Fatalf("secret_store not decoded")
	}
	if got := cfg.Secrets.secretID("gcp", "pg-password"); got != "demo-pg-password" {
		t.Fatalf("gcp id = %q", got)
	}
}

func TestSecretsConfigErrors(t *testing.T) {
	cases := map[string]struct{ from, to, want string }{
		"target without store": {`secret_store = "gcp", services`, `services`, "needs a secret_store"},
		"unknown store":        {`secret_store = "aws"`, `secret_store = "vault"`, `secret_store must be "aws", "gcp" or "host"`},
		"env clash":            {`depends_on = ["db"]`, `depends_on = ["db"], env { DB_PASSWORD_FILE = "x" }`, "set in both env and secrets"},
		"bad source":           {`generate:24`, `generate:4`, "generate:<length>"},
		"bad secret name":      {`"api-token", DB`, `"api/token", DB`, "not a valid secret name"},
		"store block missing":  {`gcp { project = "proj", prefix = "demo-" }`, ``, "needs a secrets.gcp block"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			text := strings.Replace(secretsTestConfig, c.from, c.to, 1)
			if text == secretsTestConfig {
				t.Fatalf("replacement %q did not apply", c.from)
			}
			_, err := loadSecretsTestConfig(t, text)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
		})
	}
}

func TestWithSecretsRendersMountAndUnitDeps(t *testing.T) {
	cfg, err := loadSecretsTestConfig(t, secretsTestConfig)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{secrets: map[string]secretsState{"main": {
		dir:  "/run/user/1000/qqd/secrets/demo",
		unit: "demo-secrets.service",
		revs: map[string]string{"server": "abc123", "db": "def456"},
	}}}
	svcs := cfg.Services
	server := svcs["server"]
	server.volumeNeedsU = true
	svcs["server"] = server
	out := a.withSecrets("main", svcs)
	unit := renderContainer("demo", "server", out["server"])
	for _, want := range []string{
		"After=demo-db.service demo-secrets.service\n",
		"Requires=demo-db.service demo-secrets.service\n",
		"Environment=API_TOKEN_FILE=/run/secrets/API_TOKEN\n",
		"Environment=DB_PASSWORD_FILE=/run/secrets/DB_PASSWORD\n",
		"Environment=QQD_SECRETS_REV=abc123\n",
		"Volume=/run/user/1000/qqd/secrets/demo/server:/run/secrets:ro,z\n",
		"Volume=/data/x:/x:z,U\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit missing %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "API_TOKEN=") && !strings.Contains(unit, "API_TOKEN_FILE=") {
		t.Errorf("unit carries a secret env value:\n%s", unit)
	}
	if len(cfg.Services["server"].requiresUnits) != 0 || cfg.Services["server"].Env["QQD_SECRETS_REV"] != "" {
		t.Errorf("withSecrets mutated its input")
	}
	if same := a.withSecrets("files", svcs); same["server"].Env["QQD_SECRETS_REV"] != "" {
		t.Errorf("target without fetched secrets got secret mounts")
	}
}

// AWS documentation example: IAM ListUsers signed on 2015-08-30.
func TestSignAWSv4KnownVector(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://iam.amazonaws.com/?Action=ListUsers&Version=2010-05-08", nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	creds := awsCreds{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	signAWSv4(req, nil, creds, "us-east-1", "iam", time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/iam/aws4_request, SignedHeaders=content-type;host;x-amz-date, Signature=5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization =\n%s\nwant\n%s", got, want)
	}
}

func fakeAWS(t *testing.T, values map[string]string) {
	t.Helper()
	imds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token":
			io.WriteString(w, "tok")
		case r.Header.Get("X-aws-ec2-metadata-token") != "tok":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/":
			io.WriteString(w, "host-role\n")
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/host-role":
			io.WriteString(w, `{"Code":"Success","AccessKeyId":"AK","SecretAccessKey":"SK","Token":"ST"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(imds.Close)
	sm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "secretsmanager.GetSecretValue" ||
			!strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AK/") ||
			r.Header.Get("X-Amz-Security-Token") != "ST" {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"__type":"AccessDeniedException","message":"bad request signing"}`)
			return
		}
		var in struct{ SecretId string }
		json.NewDecoder(r.Body).Decode(&in)
		v, ok := values[in.SecretId]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"__type":"com.amazonaws#ResourceNotFoundException","Message":"Secrets Manager can't find the specified secret."}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"SecretString": v, "VersionId": "v-" + in.SecretId})
	}))
	t.Cleanup(sm.Close)
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("QQD_IMDS_ENDPOINT", imds.URL)
	t.Setenv("QQD_AWS_SECRETSMANAGER_ENDPOINT", sm.URL)
}

func writeSpec(t *testing.T, spec secretSpec) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "spec.json")
	b, _ := json.Marshal(spec)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSecretsFetchAWS(t *testing.T) {
	fakeAWS(t, map[string]string{"demo/api-token": "jt-value", "demo/pg-password": "pg-value"})
	dir := filepath.Join(t.TempDir(), "run", "qqd", "secrets", "demo")
	spec := secretSpec{Project: "demo", Store: "aws", Region: "us-west-2", Dir: dir, Services: map[string]map[string]string{
		"server": {"API_TOKEN": "demo/api-token", "DB_PASSWORD": "demo/pg-password"},
		"db":     {"POSTGRES_PASSWORD": "demo/pg-password"},
	}}
	if err := os.MkdirAll(filepath.Join(dir, "gone"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dir, "server"), 0o755)
	os.WriteFile(filepath.Join(dir, "server", "OLD"), []byte("x"), 0o444)

	var out bytes.Buffer
	if err := runSecretsFetch(context.Background(), writeSpec(t, spec), false, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "value") {
		t.Fatalf("output leaks a value: %s", out.String())
	}
	got, err := os.ReadFile(filepath.Join(dir, "server", "API_TOKEN"))
	if err != nil || string(got) != "jt-value" {
		t.Fatalf("API_TOKEN = %q, %v", got, err)
	}
	fi, _ := os.Stat(filepath.Join(dir, "db", "POSTGRES_PASSWORD"))
	if fi.Mode().Perm() != 0o444 {
		t.Errorf("secret file mode = %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Dir(dir)); fi.Mode().Perm() != 0o700 {
		t.Errorf("parent dir mode = %v", fi.Mode().Perm())
	}
	for _, p := range []string{filepath.Join(dir, "gone"), filepath.Join(dir, "server", "OLD")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s should have been removed", p)
		}
	}
	var revs map[string]string
	raw, _ := os.ReadFile(filepath.Join(dir, secretsRevsFile))
	if err := json.Unmarshal(raw, &revs); err != nil || len(revs["server"]) != 12 || revs["server"] == revs["db"] {
		t.Fatalf("revisions = %s, %v", raw, err)
	}

	out.Reset()
	if err := runSecretsFetch(context.Background(), writeSpec(t, spec), true, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "-value") || !strings.Contains(out.String(), `"version":"v-demo/pg-password"`) {
		t.Fatalf("check output = %s", out.String())
	}
}

func TestSecretsFetchFailureWritesNothing(t *testing.T) {
	fakeAWS(t, map[string]string{"demo/a": "1"})
	dir := filepath.Join(t.TempDir(), "qqd", "secrets", "demo")
	spec := secretSpec{Project: "demo", Store: "aws", Region: "us-west-2", Dir: dir, Services: map[string]map[string]string{
		"server": {"A": "demo/a", "B": "demo/missing"},
	}}
	err := runSecretsFetch(context.Background(), writeSpec(t, spec), false, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "ResourceNotFoundException") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("dir written after a failed fetch")
	}
}

func TestSecretsFetchGCP(t *testing.T) {
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		io.WriteString(w, `{"access_token":"gtok","expires_in":3599}`)
	}))
	defer meta.Close()
	sm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gtok" || r.URL.Path != "/v1/projects/proj/secrets/demo-pg/versions/latest:access" {
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"denied"}}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"name":    "projects/123/secrets/demo-pg/versions/7",
			"payload": map[string]string{"data": base64.StdEncoding.EncodeToString([]byte("gcp-pg"))},
		})
	}))
	defer sm.Close()
	t.Setenv("QQD_GCP_ACCESS_TOKEN", "")
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(meta.URL, "http://"))
	t.Setenv("QQD_GCP_SECRETMANAGER_ENDPOINT", sm.URL)
	dir := filepath.Join(t.TempDir(), "qqd", "secrets", "demo")
	spec := secretSpec{Project: "demo", Store: "gcp", GCPProject: "proj", Dir: dir, Services: map[string]map[string]string{
		"db": {"POSTGRES_PASSWORD": "demo-pg"},
	}}
	if err := runSecretsFetch(context.Background(), writeSpec(t, spec), false, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "db", "POSTGRES_PASSWORD")); string(got) != "gcp-pg" {
		t.Fatalf("value = %q", got)
	}
	var out bytes.Buffer
	runSecretsFetch(context.Background(), writeSpec(t, spec), true, &out)
	if !strings.Contains(out.String(), `"version":"7"`) {
		t.Fatalf("check output = %s", out.String())
	}
}

type fakeCLICall struct {
	name  string
	args  []string
	stdin string
}

func TestSecretsPushCopiesGeneratedValueAcrossStores(t *testing.T) {
	cfg, err := loadSecretsTestConfig(t, secretsTestConfig)
	if err != nil {
		t.Fatal(err)
	}
	var calls []fakeCLICall
	run := func(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
		calls = append(calls, fakeCLICall{name, args, string(stdin)})
		joined := strings.Join(args, " ")
		switch {
		case name == "op":
			return []byte("token-from-op"), nil
		case strings.Contains(joined, "describe-secret --secret-id demo/pg-password"):
			return []byte(`{"LastChangedDate":"2026-12-14","VersionIdsToStages":{"v1":["AWSCURRENT"]}}`), nil
		case strings.Contains(joined, "describe-secret"):
			return nil, errString("An error occurred (ResourceNotFoundException) when calling the DescribeSecret operation")
		case strings.Contains(joined, "get-secret-value --secret-id demo/pg-password"):
			return []byte("existing-pg\n"), nil
		case name == "gcloud" && args[1] == "versions" && args[2] == "list":
			return nil, errString("NOT_FOUND: Secret [projects/proj/secrets/demo-pg-password] not found")
		}
		return []byte("{}"), nil
	}
	var out bytes.Buffer
	c := &secretsCLI{app: NewApp(), run: run, out: &out}
	if err := c.push(context.Background(), cfg, secretsOpts{}); err != nil {
		t.Fatal(err)
	}
	var gcpCreate, awsCreate *fakeCLICall
	for i := range calls {
		joined := strings.Join(calls[i].args, " ")
		if calls[i].name == "gcloud" && strings.HasPrefix(joined, "secrets create demo-pg-password") {
			gcpCreate = &calls[i]
		}
		if strings.Contains(joined, "create-secret --name demo/api-token") {
			awsCreate = &calls[i]
		}
		for _, a := range calls[i].args {
			if strings.Contains(a, "existing-pg") || strings.Contains(a, "token-from-op") {
				t.Fatalf("secret value in argv: %v", calls[i].args)
			}
		}
	}
	if gcpCreate == nil || gcpCreate.stdin != "existing-pg" {
		t.Fatalf("gcp pg-password should be a copy of the aws value, got %+v", gcpCreate)
	}
	if awsCreate == nil || awsCreate.stdin != "token-from-op" {
		t.Fatalf("aws api-token create = %+v", awsCreate)
	}
	if strings.Contains(out.String(), "existing-pg") || strings.Contains(out.String(), "token-from-op") {
		t.Fatalf("push output leaks a value: %s", out.String())
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestBlockMetadataDecodeAndRender(t *testing.T) {
	text := strings.Replace(secretsTestConfig, "secrets {\n  aws", "secrets {\n  block_metadata = true\n  aws", 1)
	cfg, err := loadSecretsTestConfig(t, text)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Secrets.BlockMetadata {
		t.Fatal("block_metadata not decoded")
	}
	if _, err := loadSecretsTestConfig(t, strings.Replace(text, "block_metadata = true", `block_metadata = "maybe"`, 1)); err == nil {
		t.Fatal("non-bool block_metadata accepted")
	}

	a := &App{secrets: map[string]secretsState{"main": {
		dir: "/run/qqd/secrets/demo", unit: "demo-secrets.service", root: true,
		revs: map[string]string{"server": "abc123"},
	}}}
	unit := renderContainer("demo", "server", a.withSecrets("main", cfg.Services)["server"])
	if !strings.Contains(unit, "Volume=/run/qqd/secrets/demo/server:/run/secrets:ro\n") {
		t.Errorf("root mode mount should not relabel:\n%s", unit)
	}

	rootUnit := renderRootSecretsUnit("demo", rootSecretsSpecPath("demo"))
	for _, want := range []string{
		"ExecStart=/usr/local/libexec/qqd/qqd secrets fetch --spec /etc/qqd/secrets/demo.json\n",
		"After=network-online.target qqd-metadata-block.service\n",
		"WantedBy=multi-user.target\n",
	} {
		if !strings.Contains(rootUnit, want) {
			t.Errorf("root unit missing %q:\n%s", want, rootUnit)
		}
	}
	wait := renderSecretsWaitUnit("demo", "/run/qqd/secrets/demo")
	if !strings.Contains(wait, "[ ! -r /run/qqd/secrets/demo/.revisions ]") || !strings.Contains(wait, "$$((i+1))") {
		t.Errorf("wait unit wrong:\n%s", wait)
	}
	block := renderMetadataBlockUnit("/usr/sbin/nft")
	if !strings.Contains(block, "ExecStart=/usr/sbin/nft -f /etc/qqd/metadata-block.nft\n") || !strings.Contains(block, "Before=network-pre.target systemd-user-sessions.service\n") {
		t.Errorf("metadata block unit wrong:\n%s", block)
	}
	for _, want := range []string{
		"ip daddr 169.254.169.254 tcp dport != 53 meta skuid != 0 reject",
		"ip6 daddr { fd00:ec2::254, fd20:ce::254 } tcp dport != 53 meta skuid != 0 reject",
	} {
		if !strings.Contains(metadataBlockRules, want) {
			t.Errorf("rules missing %q", want)
		}
	}
}

func TestSecretsFetchGIDIgnoredWhenNotRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as root")
	}
	dir := filepath.Join(t.TempDir(), "qqd", "secrets", "demo")
	spec := secretSpec{Project: "demo", Store: "aws", Dir: dir, GID: 4242, Services: map[string]map[string]string{"server": {"API_TOKEN": "demo/api-token"}}}
	if err := writeFetchedSecrets(spec, []fetchedSecret{{Service: "server", Env: "API_TOKEN", ID: "demo/api-token", Version: "v1", value: []byte("x")}}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("project dir mode %v, want 0700 outside root mode", st.Mode().Perm())
	}
}

const hostStoreTestConfig = `
name = "demo"
secrets {
  sources { api-token = "op://Vault/demo api/credential" }
}
services {
  server {
    image = "docker.io/library/busybox:1"
    secrets { API_TOKEN = "api-token" }
  }
}
targets {
  main { host = "10.0.0.1", user = "u", secret_store = "host" }
}
`

func TestHostStoreConfig(t *testing.T) {
	cfg, err := loadSecretsTestConfig(t, hostStoreTestConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !fetchAsRoot(cfg, "host") || fetchAsRoot(cfg, "aws") {
		t.Fatal("the host store must fetch as root, aws without block_metadata must not")
	}
	spec := buildSecretSpec(cfg, "host", "/run/qqd/secrets/demo", cfg.Services)
	if spec.StoreDir != "/var/lib/qqd/store/demo" || spec.Services["server"]["API_TOKEN"] != "api-token" {
		t.Fatalf("spec = %+v", spec)
	}
}

func TestSecretsFetchHost(t *testing.T) {
	store := t.TempDir()
	if err := os.WriteFile(filepath.Join(store, "api-token"), []byte("tok"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "qqd", "secrets", "demo")
	spec := secretSpec{Project: "demo", Store: "host", StoreDir: store, Dir: dir,
		Services: map[string]map[string]string{"server": {"API_TOKEN": "api-token"}}}
	path := writeSpec(t, spec)
	var out bytes.Buffer
	if err := runSecretsFetch(context.Background(), path, false, &out); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "server", "API_TOKEN")); err != nil || string(b) != "tok" {
		t.Fatalf("fetched %q, %v", b, err)
	}
	out.Reset()
	if err := runSecretsFetch(context.Background(), path, true, &out); err != nil {
		t.Fatal(err)
	}
	if want := `"version":"` + hostSecretVersion([]byte("tok")) + `"`; !strings.Contains(out.String(), want) {
		t.Fatalf("check output %s lacks %s", out.String(), want)
	}

	spec.Services["server"]["OTHER"] = "missing"
	if err := runSecretsFetch(context.Background(), writeSpec(t, spec), false, &out); err == nil || !strings.Contains(err.Error(), "run qqd secrets push") {
		t.Fatalf("missing secret err = %v", err)
	}
}

type hostStoreExec struct {
	mockExecutor
	cmds   []string
	stdins []string
}

func (e *hostStoreExec) Run(ctx context.Context, cmd string) (string, error) {
	return e.RunInput(ctx, cmd, nil)
}

func (e *hostStoreExec) RunInput(_ context.Context, cmd string, stdin []byte) (string, error) {
	e.cmds = append(e.cmds, cmd)
	e.stdins = append(e.stdins, string(stdin))
	return "", nil
}

func (e *hostStoreExec) Close() error { return nil }

type hostStoreFactory struct{ exec *hostStoreExec }

func (f hostStoreFactory) Local() Executor                            { return newMockExecutor("local") }
func (f hostStoreFactory) ForTarget(_ TargetConfig) (Executor, error) { return f.exec, nil }
func (f hostStoreFactory) ForBuildHost(_ BuildConfig) (Executor, error) {
	return newMockExecutor("build"), nil
}

func TestSecretsPushHostStore(t *testing.T) {
	cfg, err := loadSecretsTestConfig(t, hostStoreTestConfig)
	if err != nil {
		t.Fatal(err)
	}
	run := func(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
		if name != "op" {
			t.Fatalf("unexpected local CLI %s %v", name, args)
		}
		return []byte("token-from-op"), nil
	}
	ex := &hostStoreExec{mockExecutor: *newMockExecutor("main")}
	app := NewApp()
	app.ExecFactory = hostStoreFactory{exec: ex}
	var out bytes.Buffer
	c := &secretsCLI{app: app, run: run, out: &out}
	if err := c.push(context.Background(), cfg, secretsOpts{}); err != nil {
		t.Fatal(err)
	}
	if len(ex.cmds) != 2 {
		t.Fatalf("want a version check and a write, got %q", ex.cmds)
	}
	write := ex.cmds[1]
	if !strings.HasPrefix(write, "sudo -n sh -c ") || !strings.Contains(write, "/var/lib/qqd/store/demo/api-token") {
		t.Fatalf("write command = %s", write)
	}
	if ex.stdins[1] != "token-from-op" || strings.Contains(write, "token-from-op") {
		t.Fatalf("value must go on stdin only: cmd %s stdin %q", write, ex.stdins[1])
	}
	if !strings.Contains(out.String(), "host@main") || strings.Contains(out.String(), "token-from-op") {
		t.Fatalf("push output = %s", out.String())
	}
}

func TestPrepareSecretsHostStoreKeepsContainersRunning(t *testing.T) {
	cfg, err := loadSecretsTestConfig(t, hostStoreTestConfig)
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(t.TempDir(), "qqd_linux_amd64")
	if err := os.WriteFile(helper, []byte("helper"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QQD_HELPER_BINARY", helper)
	sum, err := fileSHA256(helper)
	if err != nil {
		t.Fatal(err)
	}
	ex := newMockExecutor("main")
	ex.stdoutFor = map[string]string{
		"uname -m":              "x86_64",
		"sha256sum":             sum,
		"id -g":                 "1000",
		`printf %s "$HOME"`:     "/home/u",
		"cat '/run/qqd/secrets": `{"server":"abc"}`,
	}
	a := NewApp()
	a.Stdout = io.Discard
	if err := a.prepareSecrets(context.Background(), cfg, EffectiveTarget{Target: cfg.Targets["main"]}, ex); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(ex.commands, "\n")
	for _, want := range []string{"/var/lib/qqd/store/demo", "restart qqd-secrets-demo.service", "start demo-secrets.service"} {
		if !strings.Contains(all, want) {
			t.Errorf("no command contains %q:\n%s", want, all)
		}
	}
	for _, bad := range []string{"restart demo-secrets.service", "nft"} {
		if strings.Contains(all, bad) {
			t.Errorf("a command contains %q:\n%s", bad, all)
		}
	}
	if st := a.secrets["main"]; !st.root || st.dir != "/run/qqd/secrets/demo" || st.revs["server"] != "abc" {
		t.Errorf("secrets state = %+v", st)
	}
}
