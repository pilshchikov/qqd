package qqd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"text/tabwriter"
)

// cliRunner runs a local CLI (aws, gcloud, op) with stdin fed from memory, so
// secret values never appear in argv or on disk.
type cliRunner func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)

func runLocalCLI(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return out, fmt.Errorf("%s %s: %s", name, args[0], msg)
	}
	return out, nil
}

type secretsCLI struct {
	app   *App
	run   cliRunner
	stdin io.Reader
	out   io.Writer
	execs map[string]Executor
}

type inputRunner interface {
	RunInput(ctx context.Context, cmd string, stdin []byte) (string, error)
}

const hostStorePrefix = "host@"

// Each host store is its own store, so its key names the target.
func storeKey(t TargetConfig) string {
	if t.SecretStore == "host" {
		return hostStorePrefix + t.Name
	}
	return t.SecretStore
}

func (c *secretsCLI) hostExec(cfg ProjectConfig, store string) (Executor, error) {
	name := strings.TrimPrefix(store, hostStorePrefix)
	if e, ok := c.execs[name]; ok {
		return e, nil
	}
	t, ok := cfg.Targets[name]
	if !ok {
		return nil, fmt.Errorf("target %q not found", name)
	}
	e, err := c.app.ExecFactory.ForTarget(t)
	if err != nil {
		return nil, err
	}
	if c.execs == nil {
		c.execs = map[string]Executor{}
	}
	c.execs[name] = e
	return e, nil
}

func (c *secretsCLI) close() {
	for _, e := range c.execs {
		e.Close()
	}
}

func (c *secretsCLI) hostRun(ctx context.Context, cfg ProjectConfig, store, script string, stdin []byte) (string, error) {
	e, err := c.hostExec(cfg, store)
	if err != nil {
		return "", err
	}
	cmd := "sudo -n sh -c " + shellQuote(script)
	if stdin == nil {
		return e.Run(ctx, cmd)
	}
	r, ok := e.(inputRunner)
	if !ok {
		return "", fmt.Errorf("%s: this connection cannot pass a value on stdin", store)
	}
	return r.RunInput(ctx, cmd, stdin)
}

type secretsOpts struct {
	cfgPaths  []string
	target    string
	update    bool
	fromStdin bool
	names     []string
}

func runSecretsCommand(args []string, stdout io.Writer) error {
	if len(args) == 0 || wantsHelp(args) {
		printCommandHelp(stdout, "secrets")
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if args[0] == "fetch" {
		var spec string
		check := false
		for i := 1; i < len(args); i++ {
			switch {
			case args[i] == "--spec" && i+1 < len(args):
				spec = args[i+1]
				i++
			case args[i] == "--check":
				check = true
			default:
				return fmt.Errorf("secrets fetch: unknown argument %q", args[i])
			}
		}
		if spec == "" {
			return errors.New("secrets fetch: --spec is required")
		}
		return runSecretsFetch(ctx, spec, check, stdout)
	}
	opts, err := parseSecretsOpts(args[1:])
	if err != nil {
		return err
	}
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	cfg, err := loadProjectConfig(opts.cfgPaths, wd)
	if err != nil {
		return err
	}
	app := NewApp()
	app.Stdout = stdout
	c := &secretsCLI{app: app, run: runLocalCLI, stdin: os.Stdin, out: stdout}
	defer c.close()
	switch args[0] {
	case "push":
		return c.push(ctx, cfg, opts)
	case "status":
		return c.status(ctx, cfg, opts)
	}
	return fmt.Errorf("secrets: unknown subcommand %q (push, status)", args[0])
}

func parseSecretsOpts(args []string) (secretsOpts, error) {
	var o secretsOpts
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case (a == "-c" || a == "--config") && i+1 < len(args):
			o.cfgPaths = append(o.cfgPaths, args[i+1])
			i++
		case (a == "-t" || a == "--target") && i+1 < len(args):
			o.target = args[i+1]
			i++
		case a == "--update":
			o.update = true
		case a == "--from-stdin":
			o.fromStdin = true
		case strings.HasPrefix(a, "-"):
			return o, fmt.Errorf("secrets: unknown flag %q", a)
		default:
			o.names = append(o.names, a)
		}
	}
	if len(o.cfgPaths) == 0 {
		return o, errors.New("-c <config> is required")
	}
	if o.fromStdin && len(o.names) != 1 {
		return o, errors.New("--from-stdin takes exactly one secret name")
	}
	return o, nil
}

func secretTargets(cfg ProjectConfig, name string) ([]TargetConfig, error) {
	if name != "" {
		t, ok := cfg.Targets[name]
		if !ok {
			return nil, fmt.Errorf("target %q not found", name)
		}
		if t.SecretStore == "" {
			return nil, fmt.Errorf("target %s has no secret_store", name)
		}
		return []TargetConfig{t}, nil
	}
	var out []TargetConfig
	for _, n := range sortedKeys(cfg.Targets) {
		if cfg.Targets[n].SecretStore != "" {
			out = append(out, cfg.Targets[n])
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no target has a secret_store")
	}
	return out, nil
}

func neededSecrets(cfg ProjectConfig, targets []TargetConfig) map[string]map[string]bool {
	need := map[string]map[string]bool{}
	for _, t := range targets {
		for _, svc := range targetServiceNames(cfg, t) {
			for _, secret := range cfg.Services[svc].Secrets {
				if need[secret] == nil {
					need[secret] = map[string]bool{}
				}
				need[secret][storeKey(t)] = true
			}
		}
	}
	return need
}

func (c *secretsCLI) push(ctx context.Context, cfg ProjectConfig, o secretsOpts) error {
	targets, err := secretTargets(cfg, o.target)
	if err != nil {
		return err
	}
	need := neededSecrets(cfg, targets)
	names := o.names
	if len(names) == 0 {
		names = sortedKeys(need)
	}
	for _, n := range names {
		if need[n] == nil {
			return fmt.Errorf("secret %q is not used by any service on the selected targets", n)
		}
	}
	for _, name := range names {
		stores := sortedKeys(need[name])
		exists, hasValue := map[string]bool{}, map[string]bool{}
		for _, store := range stores {
			v, err := c.latest(ctx, cfg, store, cfg.Secrets.secretID(store, name))
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			exists[store], hasValue[store] = v.exists, v.version != ""
		}
		var write []string
		for _, store := range stores {
			if !hasValue[store] || o.update {
				write = append(write, store)
			}
		}
		if len(write) == 0 {
			fmt.Fprintf(c.out, "%s %s already in %s\n", dim("="), bold(name), strings.Join(stores, ", "))
			continue
		}
		value, err := c.sourceValue(ctx, cfg, o, name, stores, hasValue)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for _, store := range write {
			id := cfg.Secrets.secretID(store, name)
			if err := c.write(ctx, cfg, store, id, !exists[store], value); err != nil {
				clear(value)
				return fmt.Errorf("%s: %w", name, err)
			}
			verb := "new version"
			if !exists[store] {
				verb = "created"
			}
			fmt.Fprintf(c.out, "%s %s → %s %s: %s\n", green("+"), bold(name), store, id, verb)
		}
		clear(value)
	}
	return nil
}

func (c *secretsCLI) sourceValue(ctx context.Context, cfg ProjectConfig, o secretsOpts, name string, stores []string, hasValue map[string]bool) ([]byte, error) {
	if o.fromStdin {
		b, err := io.ReadAll(bufio.NewReader(c.stdin))
		if err != nil {
			return nil, err
		}
		b = bytes.TrimRight(b, "\r\n")
		if len(b) == 0 {
			return nil, errors.New("stdin is empty")
		}
		return b, nil
	}
	raw, ok := cfg.Secrets.Sources[name]
	if !ok {
		return nil, fmt.Errorf("no source: add secrets.sources.%s or pipe the value with --from-stdin", name)
	}
	src, err := parseSecretSource(raw)
	if err != nil {
		return nil, err
	}
	if src.opRef != "" {
		b, err := c.run(ctx, nil, "op", "read", "--no-newline", src.opRef)
		if err != nil {
			return nil, err
		}
		if len(b) == 0 {
			return nil, fmt.Errorf("%s is empty", src.opRef)
		}
		return b, nil
	}
	// A generated secret used in two stores must hold the same value in both,
	// so a store that lacks it gets a copy of the existing one.
	if !o.update {
		for _, store := range stores {
			if hasValue[store] {
				return c.read(ctx, cfg, store, cfg.Secrets.secretID(store, name))
			}
		}
	}
	return generateSecret(src.genLen)
}

const secretAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

func generateSecret(n int) ([]byte, error) {
	out := make([]byte, n)
	max := big.NewInt(int64(len(secretAlphabet)))
	for i := range out {
		k, err := rand.Int(rand.Reader, max)
		if err != nil {
			return nil, err
		}
		out[i] = secretAlphabet[k.Int64()]
	}
	return out, nil
}

type storeVersion struct {
	exists  bool
	version string
	changed string
}

func (c *secretsCLI) awsArgs(cfg ProjectConfig, args ...string) []string {
	args = append(args, "--region", cfg.Secrets.AWS.Region)
	if cfg.Secrets.AWS.Profile != "" {
		args = append(args, "--profile", cfg.Secrets.AWS.Profile)
	}
	return args
}

func (c *secretsCLI) latest(ctx context.Context, cfg ProjectConfig, store, id string) (storeVersion, error) {
	if strings.HasPrefix(store, hostStorePrefix) {
		f := shellQuote(hostStoreDir(cfg.Name) + "/" + id)
		out, err := c.hostRun(ctx, cfg, store, fmt.Sprintf("if [ -f %[1]s ]; then sha256sum %[1]s | cut -c1-16; fi", f), nil)
		if err != nil {
			return storeVersion{}, fmt.Errorf("%s: %w", store, err)
		}
		v := strings.TrimSpace(out)
		return storeVersion{exists: v != "", version: v}, nil
	}
	if store == "aws" {
		out, err := c.run(ctx, nil, "aws", c.awsArgs(cfg, "secretsmanager", "describe-secret", "--secret-id", id, "--output", "json")...)
		if err != nil {
			if strings.Contains(err.Error(), "ResourceNotFoundException") {
				return storeVersion{}, nil
			}
			return storeVersion{}, err
		}
		var d struct {
			LastChangedDate    any
			DeletedDate        any
			VersionIdsToStages map[string][]string
		}
		if err := json.Unmarshal(out, &d); err != nil {
			return storeVersion{}, fmt.Errorf("aws describe-secret: %w", err)
		}
		if d.DeletedDate != nil {
			return storeVersion{}, fmt.Errorf("aws secret %s is scheduled for deletion; restore it with aws secretsmanager restore-secret first", id)
		}
		v := storeVersion{exists: true, changed: fmt.Sprint(d.LastChangedDate)}
		for ver, stages := range d.VersionIdsToStages {
			for _, s := range stages {
				if s == "AWSCURRENT" {
					v.version = ver
				}
			}
		}
		return v, nil
	}
	out, err := c.run(ctx, nil, "gcloud", "secrets", "versions", "list", id, "--project", cfg.Secrets.GCP.Project,
		"--filter=state:ENABLED", "--sort-by=~createTime", "--limit=1", "--format=json")
	if err != nil {
		if strings.Contains(err.Error(), "NOT_FOUND") || strings.Contains(err.Error(), "not found") {
			return storeVersion{}, nil
		}
		return storeVersion{}, err
	}
	var vs []struct {
		Name       string `json:"name"`
		CreateTime string `json:"createTime"`
	}
	if err := json.Unmarshal(out, &vs); err != nil {
		return storeVersion{}, fmt.Errorf("gcloud versions list: %w", err)
	}
	if len(vs) == 0 {
		return storeVersion{exists: true}, nil
	}
	return storeVersion{exists: true, version: vs[0].Name[strings.LastIndex(vs[0].Name, "/")+1:], changed: vs[0].CreateTime}, nil
}

var gcpLabelBad = regexp.MustCompile(`[^a-z0-9_-]`)

func (c *secretsCLI) write(ctx context.Context, cfg ProjectConfig, store, id string, create bool, value []byte) error {
	var err error
	switch {
	case strings.HasPrefix(store, hostStorePrefix):
		dir := hostStoreDir(cfg.Name)
		f := shellQuote(dir + "/" + id)
		script := fmt.Sprintf("umask 077 && mkdir -p %[1]s && chmod 700 %[2]s %[1]s && cat > %[3]s.tmp && mv -f %[3]s.tmp %[3]s",
			shellQuote(dir), hostStoreRoot, f)
		_, err = c.hostRun(ctx, cfg, store, script, value)
	case store == "aws" && create:
		args := []string{"secretsmanager", "create-secret", "--name", id, "--secret-string", "file:///dev/stdin",
			"--tags", "Key=managed-by,Value=qqd", "Key=qqd-project,Value=" + cfg.Name, "--output", "json"}
		if cfg.Secrets.AWS.KMSKey != "" {
			args = append(args, "--kms-key-id", cfg.Secrets.AWS.KMSKey)
		}
		_, err = c.run(ctx, value, "aws", c.awsArgs(cfg, args...)...)
	case store == "aws":
		_, err = c.run(ctx, value, "aws", c.awsArgs(cfg, "secretsmanager", "put-secret-value", "--secret-id", id, "--secret-string", "file:///dev/stdin", "--output", "json")...)
	case create:
		label := gcpLabelBad.ReplaceAllString(strings.ToLower(cfg.Name), "-")
		_, err = c.run(ctx, value, "gcloud", "secrets", "create", id, "--project", cfg.Secrets.GCP.Project, "--quiet",
			"--replication-policy=automatic", "--labels=managed-by=qqd,qqd-project="+label, "--data-file=-")
		if err != nil && strings.Contains(err.Error(), "ALREADY_EXISTS") {
			_, err = c.run(ctx, value, "gcloud", "secrets", "versions", "add", id, "--project", cfg.Secrets.GCP.Project, "--quiet", "--data-file=-")
		}
	default:
		_, err = c.run(ctx, value, "gcloud", "secrets", "versions", "add", id, "--project", cfg.Secrets.GCP.Project, "--quiet", "--data-file=-")
	}
	return err
}

func (c *secretsCLI) read(ctx context.Context, cfg ProjectConfig, store, id string) ([]byte, error) {
	if strings.HasPrefix(store, hostStorePrefix) {
		out, err := c.hostRun(ctx, cfg, store, "cat "+shellQuote(hostStoreDir(cfg.Name)+"/"+id), nil)
		return []byte(out), err
	}
	if store == "aws" {
		out, err := c.run(ctx, nil, "aws", c.awsArgs(cfg, "secretsmanager", "get-secret-value", "--secret-id", id, "--query", "SecretString", "--output", "text")...)
		if err != nil {
			return nil, err
		}
		return bytes.TrimSuffix(out, []byte("\n")), nil
	}
	return c.run(ctx, nil, "gcloud", "secrets", "versions", "access", "latest", "--secret", id, "--project", cfg.Secrets.GCP.Project)
}

func (c *secretsCLI) status(ctx context.Context, cfg ProjectConfig, o secretsOpts) error {
	targets, err := secretTargets(cfg, o.target)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(c.out, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TARGET\tSERVICE\tENV\tSECRET ID\tSTORE\tHOST\tSTATE")
	problems := 0
	latest := map[string]storeVersion{}
	for _, t := range targets {
		host, hostErr := c.hostCheck(ctx, cfg, t)
		for _, svc := range targetServiceNames(cfg, t) {
			secrets := cfg.Services[svc].Secrets
			for _, env := range sortedKeys(secrets) {
				id := cfg.Secrets.secretID(t.SecretStore, secrets[env])
				key := storeKey(t) + "\x00" + id
				v, ok := latest[key]
				if !ok {
					if v, err = c.latest(ctx, cfg, storeKey(t), id); err != nil {
						return err
					}
					latest[key] = v
				}
				h, onHost := host[svc+"\x00"+env]
				state := "ok"
				switch {
				case !v.exists || v.version == "":
					state = "missing in store: run qqd secrets push"
				case hostErr != nil:
					state = "host: " + hostErr.Error()
				case !onHost:
					state = "not on host yet: deploy"
				case h.Error != "":
					state = "host cannot read: " + h.Error
				case h.Version != v.version:
					state = "host has an older version: deploy"
				}
				if state != "ok" {
					problems++
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", t.Name, svc, env, id, shortVersion(v.version), shortVersion(h.Version), state)
			}
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if problems > 0 {
		return fmt.Errorf("%d secrets need attention", problems)
	}
	return nil
}

func (c *secretsCLI) hostCheck(ctx context.Context, cfg ProjectConfig, t TargetConfig) (map[string]fetchedSecret, error) {
	exec, err := c.app.ExecFactory.ForTarget(t)
	if err != nil {
		return nil, err
	}
	defer exec.Close()
	home := c.app.homeDirFor(ctx, t, exec)
	helper, spec, sudo := home+"/"+secretsHelperRel, secretsSpecPath(home, cfg.Name), ""
	if fetchAsRoot(cfg, t.SecretStore) {
		helper, spec, sudo = rootSecretsHelper, rootSecretsSpecPath(cfg.Name), "sudo -n "
	}
	out, err := exec.Run(ctx, fmt.Sprintf("%[3]stest -x %[1]s && %[3]stest -f %[2]s || exit 3; %[3]s%[1]s secrets fetch --spec %[2]s --check", shellQuote(helper), shellQuote(spec), sudo))
	if err != nil {
		if strings.TrimSpace(out) == "" {
			return nil, errors.New("no secrets deployed yet")
		}
		return nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(out))
	}
	res := map[string]fetchedSecret{}
	dec := json.NewDecoder(strings.NewReader(out))
	for dec.More() {
		var r fetchedSecret
		if err := dec.Decode(&r); err != nil {
			return nil, fmt.Errorf("parse host check: %w", err)
		}
		res[r.Service+"\x00"+r.Env] = r
	}
	return res, nil
}

func shortVersion(v string) string {
	if v == "" {
		return "-"
	}
	if len(v) > 8 {
		return v[:8]
	}
	return v
}
