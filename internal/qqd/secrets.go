package qqd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SecretsConfig names the cloud secret stores a project reads from and where
// `qqd secrets push` takes each value.
type SecretsConfig struct {
	AWS     AWSSecretStore    `qqd:"key=aws;required=no;type=object;desc=AWS Secrets Manager store (see Secrets AWS section)."`
	GCP     GCPSecretStore    `qqd:"key=gcp;required=no;type=object;desc=GCP Secret Manager store (see Secrets GCP section)."`
	Sources map[string]string `qqd:"key=sources;required=no;type=map string→string;desc=Secret name → where qqd secrets push reads it: op://vault/item/field (1Password CLI) or generate:<length>."`
}

type AWSSecretStore struct {
	Region  string `qqd:"key=region;required=yes;desc=Secrets Manager region."`
	Prefix  string `qqd:"key=prefix;required=no;desc=Prepended to every secret name, e.g. \"myapp/\"."`
	Profile string `qqd:"key=profile;required=no;desc=aws CLI profile qqd secrets push and status use on your machine. The host always uses its instance role."`
	KMSKey  string `qqd:"key=kms_key;required=no;desc=KMS key ID or ARN for secrets qqd creates. Default is the account's aws/secretsmanager key."`
}

type GCPSecretStore struct {
	Project string `qqd:"key=project;required=yes;desc=GCP project that holds the secrets."`
	Prefix  string `qqd:"key=prefix;required=no;desc=Prepended to every secret name, e.g. \"myapp-\"."`
}

func (s SecretsConfig) configured(store string) bool {
	switch store {
	case "aws":
		return s.AWS.Region != ""
	case "gcp":
		return s.GCP.Project != ""
	}
	return false
}

func (s SecretsConfig) secretID(store, name string) string {
	if store == "gcp" {
		return s.GCP.Prefix + name
	}
	return s.AWS.Prefix + name
}

const (
	secretsMountPath  = "/run/secrets"
	secretsRevEnv     = "QQD_SECRETS_REV"
	secretsHelperRel  = ".local/lib/qqd/qqd"
	secretsRevsFile   = ".revisions"
	secretsMinGenLen  = 16
	secretsMaxGenLen  = 4096
	secretsReleaseURL = "https://github.com/pilshchikov/qqd/releases/download"
)

var (
	envNameRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	secretNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	awsSecretRe  = regexp.MustCompile(`^[A-Za-z0-9/_+=.@-]{1,512}$`)
	gcpSecretRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)
)

func decodeSecrets(raw any) (SecretsConfig, error) {
	var s SecretsConfig
	if raw == nil {
		return s, nil
	}
	m, ok := asMap(raw)
	if !ok {
		return s, errors.New("secrets must be an object")
	}
	if a, ok := asMap(m["aws"]); ok {
		s.AWS = AWSSecretStore{
			Region:  getString(a, "region"),
			Prefix:  getString(a, "prefix"),
			Profile: getString(a, "profile"),
			KMSKey:  getString(a, "kms_key"),
		}
		if s.AWS.Region == "" {
			return s, errors.New("secrets.aws.region is required")
		}
	}
	if g, ok := asMap(m["gcp"]); ok {
		s.GCP = GCPSecretStore{Project: getString(g, "project"), Prefix: getString(g, "prefix")}
		if s.GCP.Project == "" {
			return s, errors.New("secrets.gcp.project is required")
		}
	}
	s.Sources = asStringMap(m["sources"])
	for name, src := range s.Sources {
		if !secretNameRe.MatchString(name) {
			return s, fmt.Errorf("secrets.sources: %q is not a valid secret name (letters, digits, _ and -)", name)
		}
		if _, err := parseSecretSource(src); err != nil {
			return s, fmt.Errorf("secrets.sources.%s: %w", name, err)
		}
	}
	return s, nil
}

type secretSource struct {
	opRef  string
	genLen int
}

func parseSecretSource(src string) (secretSource, error) {
	switch {
	case strings.HasPrefix(src, "op://"):
		return secretSource{opRef: src}, nil
	case strings.HasPrefix(src, "generate:"):
		n, err := strconv.Atoi(strings.TrimPrefix(src, "generate:"))
		if err != nil || n < secretsMinGenLen || n > secretsMaxGenLen {
			return secretSource{}, fmt.Errorf("generate:<length> needs a length from %d to %d (got %q)", secretsMinGenLen, secretsMaxGenLen, src)
		}
		return secretSource{genLen: n}, nil
	}
	return secretSource{}, fmt.Errorf("source must be op://... or generate:<length> (got %q)", src)
}

func validateSecretsConfig(cfg ProjectConfig) error {
	for _, name := range sortedKeys(cfg.Services) {
		svc := cfg.Services[name]
		for _, env := range sortedKeys(svc.Secrets) {
			secret := svc.Secrets[env]
			if !envNameRe.MatchString(env) {
				return fmt.Errorf("service %s secrets: %q is not a valid environment variable name", name, env)
			}
			if !secretNameRe.MatchString(secret) {
				return fmt.Errorf("service %s secrets.%s: %q is not a valid secret name (letters, digits, _ and -)", name, env, secret)
			}
			if env == secretsRevEnv {
				return fmt.Errorf("service %s secrets: %s is reserved by qqd", name, env)
			}
			for _, clash := range []string{env, env + "_FILE"} {
				if _, ok := svc.Env[clash]; ok {
					return fmt.Errorf("service %s: %s is set in both env and secrets; keep it in secrets only", name, clash)
				}
			}
		}
	}
	for _, tName := range sortedKeys(cfg.Targets) {
		t := cfg.Targets[tName]
		switch t.SecretStore {
		case "", "aws", "gcp":
		default:
			return fmt.Errorf("target %s: secret_store must be \"aws\" or \"gcp\" (got %q)", tName, t.SecretStore)
		}
		if t.SecretStore != "" && !cfg.Secrets.configured(t.SecretStore) {
			return fmt.Errorf("target %s: secret_store = %q needs a secrets.%s block", tName, t.SecretStore, t.SecretStore)
		}
		for _, svcName := range targetServiceNames(cfg, t) {
			svc := cfg.Services[svcName]
			if len(svc.Secrets) == 0 {
				continue
			}
			if t.SecretStore == "" {
				return fmt.Errorf("target %s: service %s has secrets, so the target needs secret_store = \"aws\" or \"gcp\"", tName, svcName)
			}
			for _, secret := range svc.Secrets {
				id := cfg.Secrets.secretID(t.SecretStore, secret)
				re := awsSecretRe
				if t.SecretStore == "gcp" {
					re = gcpSecretRe
				}
				if !re.MatchString(id) {
					return fmt.Errorf("target %s: secret ID %q is not valid in the %s store", tName, id, t.SecretStore)
				}
			}
		}
	}
	return nil
}

func targetServiceNames(cfg ProjectConfig, t TargetConfig) []string {
	if len(t.Services) > 0 {
		var out []string
		for _, s := range t.Services {
			if _, ok := cfg.Services[s]; ok {
				out = append(out, s)
			}
		}
		sort.Strings(out)
		return out
	}
	return sortedKeys(cfg.Services)
}

// secretSpec is written to the host. It holds secret IDs, never values.
type secretSpec struct {
	Project    string                       `json:"project"`
	Store      string                       `json:"store"`
	Region     string                       `json:"region,omitempty"`
	GCPProject string                       `json:"gcp_project,omitempty"`
	Dir        string                       `json:"dir"`
	Services   map[string]map[string]string `json:"services"`
}

func buildSecretSpec(cfg ProjectConfig, store, dir string, services map[string]ServiceConfig) secretSpec {
	spec := secretSpec{Project: cfg.Name, Store: store, Dir: dir, Services: map[string]map[string]string{}}
	if store == "aws" {
		spec.Region = cfg.Secrets.AWS.Region
	} else {
		spec.GCPProject = cfg.Secrets.GCP.Project
	}
	for name, svc := range services {
		if len(svc.Secrets) == 0 {
			continue
		}
		ids := map[string]string{}
		for env, secret := range svc.Secrets {
			ids[env] = cfg.Secrets.secretID(store, secret)
		}
		spec.Services[name] = ids
	}
	return spec
}

type secretsState struct {
	dir  string
	unit string
	revs map[string]string
}

func secretsUnitName(project string) string { return project + "-secrets.service" }

func secretsSpecPath(home, project string) string {
	return home + "/.config/qqd/secrets/" + project + ".json"
}

// prepareSecrets fetches the target's secrets onto the host before any
// container is installed. The host reads them with its own cloud identity, so
// no secret value passes through this machine or lands on the host's disk.
func (a *App) prepareSecrets(ctx context.Context, cfg ProjectConfig, eff EffectiveTarget, exec Executor) error {
	if a.secrets == nil {
		a.secrets = map[string]secretsState{}
	}
	delete(a.secrets, eff.Target.Name)
	full, err := resolveTarget(cfg, eff.Target.Name, nil)
	if err != nil {
		return err
	}
	store := eff.Target.SecretStore
	spec := buildSecretSpec(cfg, store, "", full.Services)
	if len(spec.Services) == 0 {
		return nil
	}
	fmt.Fprintf(a.Stdout, "%s fetching secrets on %s from %s\n", boldCyan("[deploy]"), dim(eff.Target.Host), store)

	rtDir, err := exec.Run(ctx, `printf %s "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"`)
	if err != nil {
		return fmt.Errorf("secrets: find runtime dir: %w", err)
	}
	rtDir = strings.TrimSpace(rtDir)
	if !strings.HasPrefix(rtDir, "/") {
		return fmt.Errorf("secrets: runtime dir %q is not absolute", rtDir)
	}
	spec.Dir = rtDir + "/qqd/secrets/" + cfg.Name

	home := a.homeDirFor(ctx, eff.Target, exec)
	helper, err := a.ensureSecretsHelper(ctx, exec, home)
	if err != nil {
		return err
	}
	specJSON, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return err
	}
	specPath := secretsSpecPath(home, cfg.Name)
	write := fmt.Sprintf("mkdir -p %s && chmod 700 %s && umask 077 && cat > %s <<'QD_EOF'\n%s\nQD_EOF",
		shellQuote(filepath.Dir(specPath)), shellQuote(filepath.Dir(specPath)), shellQuote(specPath), specJSON)
	if _, err := exec.Run(ctx, write); err != nil {
		return fmt.Errorf("secrets: write spec: %w", err)
	}

	st := secretsState{dir: spec.Dir}
	sel := a.lifecycleFor(ctx, eff.Target, exec)
	if sel.Backend == "direct" {
		if out, err := exec.Run(ctx, fmt.Sprintf("%s secrets fetch --spec %s", shellQuote(helper), shellQuote(specPath))); err != nil {
			return fmt.Errorf("secrets: fetch on %s failed: %w\n%s", eff.Target.Host, err, strings.TrimSpace(out))
		}
	} else {
		unit := secretsUnitName(cfg.Name)
		unitDir := home + "/.config/systemd/user"
		if err := writeUnitFile(ctx, exec, "", unitDir, unit, renderSecretsUnit(cfg.Name, helper, specPath)); err != nil {
			return fmt.Errorf("secrets: write %s: %w", unit, err)
		}
		cmd := fmt.Sprintf("%[1]s daemon-reload && %[1]s enable %[2]s >/dev/null 2>&1 && %[1]s restart %[2]s", a.sctl(), unit)
		if _, err := exec.Run(ctx, cmd); err != nil {
			logs, _ := exec.Run(ctx, fmt.Sprintf("journalctl --user -u %s -n 20 --no-pager 2>&1 || true", unit))
			return fmt.Errorf("secrets: %s failed on %s: %w\n%s", unit, eff.Target.Host, err, strings.TrimSpace(logs))
		}
		st.unit = unit
	}
	out, err := exec.Run(ctx, "cat "+shellQuote(spec.Dir+"/"+secretsRevsFile))
	if err != nil {
		return fmt.Errorf("secrets: read revisions: %w", err)
	}
	if err := json.Unmarshal([]byte(out), &st.revs); err != nil {
		return fmt.Errorf("secrets: parse revisions: %w", err)
	}
	a.secrets[eff.Target.Name] = st
	n := 0
	for _, ids := range spec.Services {
		n += len(ids)
	}
	fmt.Fprintf(a.Stdout, "  %s %d secrets for %d services in %s\n", green("fetched"), n, len(spec.Services), dim(spec.Dir))
	return nil
}

func renderSecretsUnit(project, helper, specPath string) string {
	return fmt.Sprintf(`# qqd-project: %s
[Unit]
Description=qqd secrets for %s

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=%s secrets fetch --spec %s
Restart=on-failure
RestartSec=15s

[Install]
WantedBy=default.target
`, project, project, systemdEscapePath(helper), systemdEscapePath(specPath))
}

func systemdEscapePath(p string) string { return strings.ReplaceAll(p, "%", "%%") }

// QQD_SECRETS_REV changes the unit when a secret gets a new version, so the
// next deploy restarts the service.
func (a *App) withSecrets(target string, services map[string]ServiceConfig) map[string]ServiceConfig {
	st, ok := a.secrets[target]
	if !ok {
		return services
	}
	out := make(map[string]ServiceConfig, len(services))
	for name, svc := range services {
		if len(svc.Secrets) > 0 {
			svc = svc.Clone()
			if svc.Env == nil {
				svc.Env = map[string]string{}
			}
			for env := range svc.Secrets {
				svc.Env[env+"_FILE"] = secretsMountPath + "/" + env
			}
			svc.Env[secretsRevEnv] = st.revs[name]
			svc.Volumes = append(svc.Volumes, st.dir+"/"+name+":"+secretsMountPath+":ro,z")
			if st.unit != "" {
				svc.requiresUnits = append(svc.requiresUnits, st.unit)
			}
		}
		out[name] = svc
	}
	return out
}

func (a *App) ensureSecretsHelper(ctx context.Context, exec Executor, home string) (string, error) {
	arch, err := exec.Run(ctx, "uname -m")
	if err != nil {
		return "", fmt.Errorf("secrets: uname: %w", err)
	}
	goarch, ok := map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[strings.TrimSpace(arch)]
	if !ok {
		return "", fmt.Errorf("secrets: unsupported host architecture %q", strings.TrimSpace(arch))
	}
	local, err := localHelperBinary(ctx, goarch)
	if err != nil {
		return "", err
	}
	sum, err := fileSHA256(local)
	if err != nil {
		return "", err
	}
	remote := home + "/" + secretsHelperRel
	sumCmd := fmt.Sprintf("sha256sum %s 2>/dev/null | cut -d' ' -f1", shellQuote(remote))
	if out, _ := exec.Run(ctx, sumCmd); strings.TrimSpace(out) == sum {
		return remote, nil
	}
	if _, err := exec.Run(ctx, "mkdir -p "+shellQuote(filepath.Dir(remote))); err != nil {
		return "", err
	}
	if err := exec.CopyTo(ctx, local, remote+".tmp"); err != nil {
		return "", fmt.Errorf("secrets: upload helper: %w", err)
	}
	if _, err := exec.Run(ctx, fmt.Sprintf("chmod 755 %[1]s.tmp && mv -f %[1]s.tmp %[1]s", shellQuote(remote))); err != nil {
		return "", err
	}
	if out, _ := exec.Run(ctx, sumCmd); strings.TrimSpace(out) != sum {
		return "", errors.New("secrets: helper checksum on the host does not match after upload")
	}
	return remote, nil
}

// localHelperBinary finds a qqd binary for linux/<arch>: QQD_HELPER_BINARY,
// this binary when it already is one, the builds `make install` leaves next
// to it, or the matching GitHub release (checksum verified).
func localHelperBinary(ctx context.Context, arch string) (string, error) {
	if p := os.Getenv("QQD_HELPER_BINARY"); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("QQD_HELPER_BINARY: %w", err)
		}
		return p, nil
	}
	self, _ := os.Executable()
	if runtime.GOOS == "linux" && runtime.GOARCH == arch && self != "" {
		return self, nil
	}
	name := "qqd_linux_" + arch
	var candidates []string
	if self != "" {
		if real, err := filepath.EvalSymlinks(self); err == nil {
			self = real
		}
		candidates = append(candidates, filepath.Join(filepath.Dir(self), "..", "share", "qqd", "bin", name))
	}
	if h, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(h, ".local", "share", "qqd", "bin", name))
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}
	if buildVersion == "" || buildVersion == "dev" {
		return "", fmt.Errorf("secrets: no %s next to this dev build. Run `make install` in the qqd repo, or set QQD_HELPER_BINARY", name)
	}
	return downloadReleaseHelper(ctx, buildVersion, name)
}

func downloadReleaseHelper(ctx context.Context, version, name string) (string, error) {
	cacheRoot, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cacheRoot, "qqd", "bin", version)
	path := filepath.Join(dir, name)
	client := &http.Client{Timeout: 5 * time.Minute}
	sums, err := httpGetBytes(ctx, client, fmt.Sprintf("%s/%s/checksums.txt", secretsReleaseURL, version))
	if err != nil {
		return "", fmt.Errorf("secrets: release checksums: %w", err)
	}
	want := ""
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == name {
			want = f[0]
		}
	}
	if want == "" {
		return "", fmt.Errorf("secrets: release %s has no checksum for %s", version, name)
	}
	if got, err := fileSHA256(path); err == nil && got == want {
		return path, nil
	}
	body, err := httpGetBytes(ctx, client, fmt.Sprintf("%s/%s/%s", secretsReleaseURL, version, name))
	if err != nil {
		return "", fmt.Errorf("secrets: download %s: %w", name, err)
	}
	h := sha256.Sum256(body)
	if hex.EncodeToString(h[:]) != want {
		return "", fmt.Errorf("secrets: %s from release %s fails its checksum", name, version)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, body, 0o755); err != nil {
		return "", err
	}
	return path, nil
}

func httpGetBytes(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
