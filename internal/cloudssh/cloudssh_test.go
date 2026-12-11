package cloudssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// fakeCLI answers provider CLI calls by matching a substring of the command line.
type fakeCLI struct {
	mu      sync.Mutex
	replies map[string]string
	calls   []string
	onCall  func(line string, args []string)
}

func (f *fakeCLI) run(_ context.Context, name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	f.calls = append(f.calls, line)
	hook := f.onCall
	f.mu.Unlock()
	if hook != nil {
		hook(line, args)
	}
	for match, reply := range f.replies {
		if strings.Contains(line, match) {
			return []byte(reply), nil
		}
	}
	return nil, errors.New("unexpected call: " + line)
}

func (f *fakeCLI) count(match string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.Contains(c, match) {
			n++
		}
	}
	return n
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestResolver(t *testing.T, cli *fakeCLI) (*Resolver, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)}
	return &Resolver{
		Run: cli.run, Now: c.now, Dir: t.TempDir(),
		Patience: 5 * time.Second, Retry: 10 * time.Millisecond,
	}, c
}

const gceInstance = `{
  "id": "4242",
  "status": "RUNNING",
  "metadata": {"items": [
    {"key": "enable-oslogin", "value": "FALSE"},
    {"key": "ssh-keys", "value": "alice:ssh-ed25519 AAAAexisting alice@laptop\n"}
  ]},
  "networkInterfaces": [{"networkIP": "10.1.2.3", "accessConfigs": [{"natIP": "203.0.113.7"}]}]
}`

var gceSpec = Spec{Provider: "gcloud", Instance: "web-1", Zone: "zone-a", Project: "demo", User: "deploy"}

// keyListFrom reads the key list a metadata update was given.
func keyListFrom(t *testing.T, args []string) string {
	t.Helper()
	for _, a := range args {
		if path, ok := strings.CutPrefix(a, "--metadata-from-file=ssh-keys="); ok {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read key list: %v", err)
			}
			return string(data)
		}
	}
	t.Fatalf("no key list in %v", args)
	return ""
}

func TestGcloudRegistersKeyOnInstanceAndReusesIt(t *testing.T) {
	var lists []string
	cli := &fakeCLI{replies: map[string]string{
		"instances describe":   gceInstance,
		"add-metadata":         "",
		"get-guest-attributes": "[]",
	}}
	cli.onCall = func(line string, args []string) {
		if strings.Contains(line, "add-metadata") {
			lists = append(lists, keyListFrom(t, args))
		}
	}
	r, clk := newTestResolver(t, cli)

	acc, err := r.Ensure(context.Background(), gceSpec)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if acc.Host != "203.0.113.7" || acc.User != "deploy" || acc.HostKeyAlias != "gce-4242" || !acc.Fresh {
		t.Fatalf("unexpected access: %+v", acc)
	}
	if info, err := os.Stat(acc.KeyPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("private key must exist with mode 0600: %v %v", info, err)
	}
	if len(lists) != 1 {
		t.Fatalf("want one metadata update, got %d", len(lists))
	}
	first := lists[0]
	if !strings.Contains(first, "alice:ssh-ed25519 AAAAexisting alice@laptop") {
		t.Fatalf("existing keys must be kept:\n%s", first)
	}
	if !strings.Contains(first, `deploy:ssh-ed25519 `) || !strings.Contains(first, `"expireOn":"2030-01-02T04:04:05+0000"`) {
		t.Fatalf("new key must carry the user and a one hour expiry:\n%s", first)
	}
	for _, c := range cli.calls {
		if strings.Contains(c, "add-metadata") && !strings.Contains(c, "web-1 --zone zone-a --project demo") {
			t.Fatalf("key must be scoped to the instance: %s", c)
		}
	}

	clk.t = clk.t.Add(30 * time.Minute)
	again, err := r.Ensure(context.Background(), gceSpec)
	if err != nil || again.Fresh || again.KeyPath != acc.KeyPath {
		t.Fatalf("a valid key must be reused: %+v %v", again, err)
	}
	if n := cli.count("gcloud"); n != 3 {
		t.Fatalf("reuse must not call the CLI, saw %d calls: %v", n, cli.calls)
	}

	clk.t = clk.t.Add(27 * time.Minute)
	if _, err := r.Ensure(context.Background(), gceSpec); err != nil {
		t.Fatalf("renew: %v", err)
	}
	if len(lists) != 2 {
		t.Fatalf("a key close to expiry must be replaced, got %d updates", len(lists))
	}
	oldKey := strings.Fields(strings.SplitN(first, "deploy:", 2)[1])[1]
	if strings.Contains(lists[1], oldKey) {
		t.Fatalf("the replaced key must leave the list:\n%s", lists[1])
	}
}

func TestGcloudLoginProfileSuppliesTheUser(t *testing.T) {
	inst := strings.Replace(gceInstance, `"value": "FALSE"`, `"value": "TRUE"`, 1)
	cli := &fakeCLI{replies: map[string]string{
		"instances describe":    inst,
		"os-login ssh-keys add": `{"loginProfile":{"posixAccounts":[{"username":"other"},{"username":"jo_example_org","primary":true}]}}`,
		"get-guest-attributes":  `[{"key":"ssh-ed25519","value":"` + testHostKeyBlob(t) + `"}]`,
	}}
	r, _ := newTestResolver(t, cli)
	spec := gceSpec
	spec.Address = "internal"
	spec.KeyTTL = 10 * time.Minute

	acc, err := r.Ensure(context.Background(), spec)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if acc.User != "jo_example_org" || acc.Host != "10.1.2.3" {
		t.Fatalf("unexpected access: %+v", acc)
	}
	if cli.count("--ttl=600s") != 1 || cli.count("add-metadata") != 0 {
		t.Fatalf("profile login must not touch instance metadata: %v", cli.calls)
	}
	if got := acc.HostKeyAlgorithms(); len(got) != 1 || got[0] != ssh.KeyAlgoED25519 {
		t.Fatalf("published host keys must be pinned up front, got %v", got)
	}
}

func TestProjectSettingDecidesWhenInstanceIsSilent(t *testing.T) {
	inst := strings.Replace(gceInstance, `{"key": "enable-oslogin", "value": "FALSE"},`, "", 1)
	cli := &fakeCLI{replies: map[string]string{
		"instances describe":    inst,
		"project-info describe": `{"commonInstanceMetadata":{"items":[{"key":"enable-oslogin","value":"true"}]}}`,
		"os-login ssh-keys add": `{"loginProfile":{"posixAccounts":[{"username":"jo"}]}}`,
		"get-guest-attributes":  "[]",
	}}
	r, _ := newTestResolver(t, cli)
	acc, err := r.Ensure(context.Background(), gceSpec)
	if err != nil || acc.User != "jo" {
		t.Fatalf("want profile user, got %+v %v", acc, err)
	}
}

func TestStoppedInstanceIsReportedByState(t *testing.T) {
	cli := &fakeCLI{replies: map[string]string{
		"instances describe": strings.Replace(gceInstance, "RUNNING", "SUSPENDED", 1),
	}}
	r, _ := newTestResolver(t, cli)
	_, err := r.Ensure(context.Background(), gceSpec)
	if err == nil || !strings.Contains(err.Error(), "web-1 is SUSPENDED") {
		t.Fatalf("want a state error, got %v", err)
	}
	if cli.count("add-metadata") != 0 {
		t.Fatal("no key may be registered on an instance that is not running")
	}
}

const ec2Instance = `{"Reservations":[{"Instances":[{"InstanceId":"i-0abc","State":{"Name":"running"},"PrivateIpAddress":"172.16.0.9"}]}]}`

var ec2Spec = Spec{Provider: "aws", Instance: "i-0abc", Region: "moon-1", Profile: "ops", User: "admin"}

func TestAwsPushesKeyAndRenewsWithinTheMinute(t *testing.T) {
	cli := &fakeCLI{replies: map[string]string{
		"describe-instances":  ec2Instance,
		"send-ssh-public-key": `{"RequestId":"r","Success":true}`,
	}}
	r, clk := newTestResolver(t, cli)

	acc, err := r.Ensure(context.Background(), ec2Spec)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if acc.Host != "172.16.0.9" || acc.User != "admin" || acc.HostKeyAlias != "ec2-i-0abc" {
		t.Fatalf("unexpected access: %+v", acc)
	}
	want := "--instance-id i-0abc --instance-os-user admin --ssh-public-key file://" + acc.KeyPath + ".pub --region moon-1 --profile ops"
	if cli.count(want) != 1 {
		t.Fatalf("push call missing %q in %v", want, cli.calls)
	}

	clk.t = clk.t.Add(30 * time.Second)
	if again, _ := r.Ensure(context.Background(), ec2Spec); again.Fresh {
		t.Fatal("a key pushed 30s ago is still good")
	}
	clk.t = clk.t.Add(20 * time.Second)
	if again, _ := r.Ensure(context.Background(), ec2Spec); !again.Fresh {
		t.Fatal("a key pushed 50s ago must be pushed again")
	}
}

func TestAwsRefusedKeyIsAnError(t *testing.T) {
	cli := &fakeCLI{replies: map[string]string{
		"describe-instances":  ec2Instance,
		"send-ssh-public-key": `{"Success":false}`,
	}}
	r, _ := newTestResolver(t, cli)
	if _, err := r.Ensure(context.Background(), ec2Spec); err == nil {
		t.Fatal("want an error when the key is not accepted")
	}
}

func TestSpecValidation(t *testing.T) {
	cases := map[string]Spec{
		"provider": {Instance: "x", User: "u"},
		"unknown":  {Provider: "other", Instance: "x", User: "u"},
		"zone":     {Provider: "gcloud", Instance: "x", User: "u"},
		"instance": {Provider: "aws", User: "u"},
		"user":     {Provider: "aws", Instance: "x"},
		"address":  {Provider: "aws", Instance: "x", User: "u", Address: "public"},
		"key_ttl":  {Provider: "aws", Instance: "x", User: "u", KeyTTL: time.Second},
	}
	for word, spec := range cases {
		if err := spec.Validate(); err == nil || !strings.Contains(err.Error(), word) {
			t.Errorf("%s: want an error naming it, got %v", word, err)
		}
	}
}

func testHostKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func testHostKeyBlob(t *testing.T) string {
	return strings.Fields(string(ssh.MarshalAuthorizedKey(testHostKey(t).PublicKey())))[1]
}

func TestHostKeyIsPinnedOnFirstUse(t *testing.T) {
	acc := Access{KeyPath: "/k", HostKeyAlias: "vm-1", KnownHosts: t.TempDir() + "/known_hosts"}
	first, second := testHostKey(t).PublicKey(), testHostKey(t).PublicKey()

	if opts := strings.Join(acc.SSHOptions(false), " "); !strings.Contains(opts, "StrictHostKeyChecking=accept-new") {
		t.Fatalf("an unpinned host is accepted once: %s", opts)
	}
	check := acc.HostKeyCallback()
	if err := check("ignored:22", &net.TCPAddr{}, first); err != nil {
		t.Fatalf("first key: %v", err)
	}
	if err := check("moved:22", &net.TCPAddr{}, first); err != nil {
		t.Fatalf("same key from a new address: %v", err)
	}
	if err := check("ignored:22", &net.TCPAddr{}, second); err == nil {
		t.Fatal("a different key must be refused")
	}
	other := acc
	other.HostKeyAlias = "vm-2"
	if err := other.HostKeyCallback()("ignored:22", &net.TCPAddr{}, second); err != nil {
		t.Fatalf("pins are per instance: %v", err)
	}
	opts := strings.Join(acc.SSHOptions(false), " ")
	for _, want := range []string{"-i /k", "IdentitiesOnly=yes", "HostKeyAlias=vm-1", "StrictHostKeyChecking=yes"} {
		if !strings.Contains(opts, want) {
			t.Fatalf("ssh options miss %q: %s", want, opts)
		}
	}
	if opts := strings.Join(acc.SSHOptions(true), " "); strings.Contains(opts, "HostKeyAlias") {
		t.Fatalf("insecure mode skips pinning: %s", opts)
	}
}

// sshServer accepts logins only for keys in its allowed set.
type sshServer struct {
	mu       sync.Mutex
	allowed  map[string]bool
	attempts int
	addr     *net.TCPAddr
}

func startSSHServer(t *testing.T) *sshServer {
	t.Helper()
	s := &sshServer{allowed: map[string]bool{}}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.attempts++
			if s.allowed[string(key.Marshal())] {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	cfg.AddHostKey(testHostKey(t))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s.addr = ln.Addr().(*net.TCPAddr)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				if sc, chans, reqs, err := ssh.NewServerConn(conn, cfg); err == nil {
					go ssh.DiscardRequests(reqs)
					for range chans {
					}
					sc.Close()
				}
			}()
		}
	}()
	return s
}

func (s *sshServer) allow(t *testing.T, pubFile string) {
	data, err := os.ReadFile(pubFile)
	if err != nil {
		t.Errorf("read pushed key: %v", err)
		return
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey(data)
	if err != nil {
		t.Errorf("parse pushed key: %v", err)
		return
	}
	s.mu.Lock()
	s.allowed[string(key.Marshal())] = true
	s.mu.Unlock()
}

func pushedKeyFile(args []string) string {
	for _, a := range args {
		if path, ok := strings.CutPrefix(a, "file://"); ok {
			return path
		}
	}
	return ""
}

func TestDialWaitsUntilTheNewKeyIsAccepted(t *testing.T) {
	server := startSSHServer(t)
	cli := &fakeCLI{replies: map[string]string{
		"describe-instances":  ec2Instance,
		"send-ssh-public-key": `{"Success":true}`,
	}}
	cli.onCall = func(line string, args []string) {
		if strings.Contains(line, "send-ssh-public-key") {
			file := pushedKeyFile(args)
			time.AfterFunc(60*time.Millisecond, func() { server.allow(t, file) })
		}
	}
	r, _ := newTestResolver(t, cli)
	spec := ec2Spec
	spec.Host = "127.0.0.1"

	client, acc, err := r.Dial(context.Background(), spec, server.addr.Port, false)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	client.Close()
	if acc.User != "admin" || server.attempts < 2 {
		t.Fatalf("want a retried login as admin, got user=%s attempts=%d", acc.User, server.attempts)
	}
}

func TestDialReplacesACachedKeyTheServerNoLongerAccepts(t *testing.T) {
	server := startSSHServer(t)
	cli := &fakeCLI{replies: map[string]string{
		"describe-instances":  ec2Instance,
		"send-ssh-public-key": `{"Success":true}`,
	}}
	r, _ := newTestResolver(t, cli)
	spec := ec2Spec
	spec.Host = "127.0.0.1"
	if _, err := r.Ensure(context.Background(), spec); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	cli.onCall = func(line string, args []string) {
		if strings.Contains(line, "send-ssh-public-key") {
			server.allow(t, pushedKeyFile(args))
		}
	}
	client, _, err := r.Dial(context.Background(), spec, server.addr.Port, false)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	client.Close()
	if n := cli.count("send-ssh-public-key"); n != 2 {
		t.Fatalf("want one more key push after the rejection, got %d", n)
	}
}

func TestDialGivesUpWhenTheKeyIsNeverAccepted(t *testing.T) {
	server := startSSHServer(t)
	cli := &fakeCLI{replies: map[string]string{
		"describe-instances":  ec2Instance,
		"send-ssh-public-key": `{"Success":true}`,
	}}
	r, _ := newTestResolver(t, cli)
	r.Patience = 50 * time.Millisecond
	spec := ec2Spec
	spec.Host = "127.0.0.1"
	if _, _, err := r.Dial(context.Background(), spec, server.addr.Port, false); err == nil {
		t.Fatal("want an error once patience runs out")
	}
}
