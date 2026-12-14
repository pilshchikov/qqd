// Package cloudssh reaches a cloud VM over SSH without a long-lived key.
// It asks the provider CLI to accept a freshly generated public key on one
// instance for a short time, then hands back what an SSH client needs.
package cloudssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// DefaultKeyTTL is how long a registered key stays valid when the provider
// lets the caller choose.
const DefaultKeyTTL = time.Hour

// Spec names one VM and the login to open on it.
type Spec struct {
	Provider string // "gcloud" or "aws"
	Instance string
	Zone     string // gcloud
	Project  string // gcloud, optional
	Region   string // aws, optional
	Profile  string // aws, optional
	// Address picks the IP to dial when Host is empty: "internal", "external",
	// or "" for external when the instance has one.
	Address string
	KeyTTL  time.Duration
	Host    string
	User    string
}

// Validate reports the first problem that would stop Ensure.
func (s Spec) Validate() error {
	switch s.Provider {
	case "gcloud":
		if s.Zone == "" {
			return errors.New("cloud: zone is required for provider \"gcloud\"")
		}
	case "aws":
	case "":
		return errors.New("cloud: provider is required (\"gcloud\" or \"aws\")")
	default:
		return fmt.Errorf("cloud: unknown provider %q (use \"gcloud\" or \"aws\")", s.Provider)
	}
	if s.Instance == "" {
		return errors.New("cloud: instance is required")
	}
	if s.User == "" {
		return errors.New("cloud: user is required")
	}
	switch s.Address {
	case "", "internal", "external":
	default:
		return fmt.Errorf("cloud: address must be \"internal\" or \"external\" (got %q)", s.Address)
	}
	if s.KeyTTL < 0 || (s.KeyTTL > 0 && s.KeyTTL < time.Minute) {
		return errors.New("cloud: key_ttl must be at least 1m")
	}
	return nil
}

// Access is everything an SSH client needs for one connection.
type Access struct {
	Host         string
	User         string
	KeyPath      string
	HostKeyAlias string
	KnownHosts   string
	// Fresh is true when this call registered the key, so the VM may need a
	// few seconds before it accepts it.
	Fresh bool
}

// Runner executes a provider CLI and returns its stdout.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Resolver turns a Spec into Access, reusing a registered key until it nears expiry.
type Resolver struct {
	Run Runner
	Now func() time.Time
	Dir string
	// Patience bounds how long Dial waits for a new key to be accepted.
	Patience time.Duration
	Retry    time.Duration
}

// NewResolver stores keys under the user cache directory of the named tool.
func NewResolver(tool string) (*Resolver, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("cloud: locate cache dir: %w", err)
	}
	return &Resolver{
		Run:      runCLI,
		Now:      time.Now,
		Dir:      filepath.Join(base, tool, "cloudssh"),
		Patience: 90 * time.Second,
		Retry:    2 * time.Second,
	}, nil
}

func runCLI(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, fmt.Errorf("%s CLI not found in PATH", name)
		}
		return nil, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args[:min(len(args), 3)], " "), err, lastLines(stderr.String(), 3))
	}
	return stdout.Bytes(), nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

type instance struct {
	ID       string
	State    string
	Running  bool
	Internal string
	External string
	Metadata map[string]string
}

type grant struct {
	User    string
	Pub     string // "<type> <base64>"
	PrevPub string
	PubFile string
	Now     time.Time
	TTL     time.Duration
}

type provider interface {
	describe(ctx context.Context) (instance, error)
	// authorize makes g.Pub valid for login and returns the login user and expiry.
	authorize(ctx context.Context, inst instance, g grant) (string, time.Time, error)
	// hostKeys returns the VM's host keys when the provider publishes them.
	hostKeys(ctx context.Context) []string
	alias(inst instance) string
}

func newProvider(spec Spec, run Runner) provider {
	if spec.Provider == "aws" {
		return awsCLI{spec: spec, run: run}
	}
	return gcloudCLI{spec: spec, run: run}
}

type state struct {
	Alias     string    `json:"alias"`
	Host      string    `json:"host"`
	User      string    `json:"user"`
	PublicKey string    `json:"public_key"`
	Issued    time.Time `json:"issued"`
	Expires   time.Time `json:"expires"`
}

// usable leaves a margin so a key about to expire is not handed to a
// connection that opens a moment later.
func (st state) usable(now time.Time) bool {
	margin := st.Expires.Sub(st.Issued) / 4
	if margin > 5*time.Minute {
		margin = 5 * time.Minute
	}
	return st.Expires.Sub(now) > margin
}

func (r *Resolver) base(spec Spec) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		spec.Provider, spec.Project, spec.Zone, spec.Region, spec.Profile, spec.Instance, spec.User,
	}, "\x00")))
	return filepath.Join(r.Dir, hex.EncodeToString(sum[:10]))
}

func (r *Resolver) load(spec Spec) (state, bool) {
	var st state
	data, err := os.ReadFile(r.base(spec) + ".json")
	if err != nil || json.Unmarshal(data, &st) != nil {
		return state{}, false
	}
	if _, err := os.Stat(r.base(spec)); err != nil {
		return state{}, false
	}
	return st, true
}

func (r *Resolver) access(spec Spec, st state, fresh bool) Access {
	host := spec.Host
	if host == "" {
		host = st.Host
	}
	return Access{
		Host:         host,
		User:         st.User,
		KeyPath:      r.base(spec),
		HostKeyAlias: st.Alias,
		KnownHosts:   filepath.Join(r.Dir, "known_hosts"),
		Fresh:        fresh,
	}
}

// Ensure returns working access, registering a new key only when the cached
// one is missing or close to expiry.
func (r *Resolver) Ensure(ctx context.Context, spec Spec) (Access, error) {
	if err := spec.Validate(); err != nil {
		return Access{}, err
	}
	if st, ok := r.load(spec); ok && st.usable(r.Now()) {
		return r.access(spec, st, false), nil
	}
	return r.register(ctx, spec)
}

// Forget drops the cached key so the next Ensure registers a new one.
func (r *Resolver) Forget(spec Spec) {
	os.Remove(r.base(spec) + ".json")
}

func (r *Resolver) register(ctx context.Context, spec Spec) (Access, error) {
	p := newProvider(spec, r.Run)
	inst, err := p.describe(ctx)
	if err != nil {
		return Access{}, err
	}
	if !inst.Running {
		return Access{}, fmt.Errorf("cloud: instance %s is %s, not running", spec.Instance, inst.State)
	}
	host := spec.Host
	if host == "" {
		if host = pickAddress(spec.Address, inst); host == "" {
			return Access{}, fmt.Errorf("cloud: instance %s has no %s address", spec.Instance, addressName(spec.Address))
		}
	}

	prev, _ := r.load(spec)
	r.Forget(spec)
	if err := os.MkdirAll(r.Dir, 0o700); err != nil {
		return Access{}, fmt.Errorf("cloud: create %s: %w", r.Dir, err)
	}
	pub, keyPEM, err := newKey()
	if err != nil {
		return Access{}, err
	}
	base := r.base(spec)
	if err := writeFile(base, keyPEM, 0o600); err != nil {
		return Access{}, err
	}
	if err := writeFile(base+".pub", []byte(pub+"\n"), 0o600); err != nil {
		return Access{}, err
	}

	ttl := spec.KeyTTL
	if ttl == 0 {
		ttl = DefaultKeyTTL
	}
	now := r.Now()
	user, expires, err := p.authorize(ctx, inst, grant{
		User: spec.User, Pub: pub, PrevPub: prev.PublicKey, PubFile: base + ".pub", Now: now, TTL: ttl,
	})
	if err != nil {
		return Access{}, err
	}

	st := state{Alias: p.alias(inst), Host: host, User: user, PublicKey: pub, Issued: now, Expires: expires}
	store := hostStore{path: filepath.Join(r.Dir, "known_hosts")}
	if len(store.keys(st.Alias)) == 0 {
		for _, line := range p.hostKeys(ctx) {
			if key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)); err == nil {
				store.add(st.Alias, key)
			}
		}
	}
	data, _ := json.Marshal(st)
	if err := writeFile(base+".json", data, 0o600); err != nil {
		return Access{}, err
	}
	return r.access(spec, st, true), nil
}

func pickAddress(want string, inst instance) string {
	switch want {
	case "internal":
		return inst.Internal
	case "external":
		return inst.External
	}
	if inst.External != "" {
		return inst.External
	}
	return inst.Internal
}

func addressName(want string) string {
	if want == "" {
		return "reachable"
	}
	return want
}

func newKey() (pub string, keyPEM []byte, err error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", nil, fmt.Errorf("cloud: generate key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		return "", nil, fmt.Errorf("cloud: encode key: %w", err)
	}
	sshPub, err := ssh.NewPublicKey(public)
	if err != nil {
		return "", nil, fmt.Errorf("cloud: encode key: %w", err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))), pem.EncodeToMemory(block), nil
}

// writeFile replaces path in one step so a reader never sees half a key.
func writeFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return fmt.Errorf("cloud: write %s: %w", path, err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(mode); err == nil {
		_, err = tmp.Write(data)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		return fmt.Errorf("cloud: write %s: %w", path, err)
	}
	return nil
}
