package cloudssh

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
)

// hostStore pins host keys by instance alias, so a VM keeps its identity
// when its address changes and a changed key is refused.
type hostStore struct{ path string }

func (h hostStore) keys(alias string) []ssh.PublicKey {
	data, err := os.ReadFile(h.path)
	if err != nil {
		return nil
	}
	var out []ssh.PublicKey
	for _, line := range strings.Split(string(data), "\n") {
		name, rest, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || name != alias {
			continue
		}
		if key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(rest)); err == nil {
			out = append(out, key)
		}
	}
	return out
}

func (h hostStore) add(alias string, key ssh.PublicKey) error {
	f, err := os.OpenFile(h.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("cloud: pin host key: %w", err)
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%s %s", alias, ssh.MarshalAuthorizedKey(key))
	return err
}

// HostKeyCallback trusts the first key seen for the instance and refuses any
// other key afterwards.
func (a Access) HostKeyCallback() ssh.HostKeyCallback {
	store := hostStore{path: a.KnownHosts}
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		known := store.keys(a.HostKeyAlias)
		if len(known) == 0 {
			return store.add(a.HostKeyAlias, key)
		}
		for _, k := range known {
			if bytes.Equal(k.Marshal(), key.Marshal()) {
				return nil
			}
		}
		return fmt.Errorf("cloud: host key of %s differs from the one pinned in %s", a.HostKeyAlias, a.KnownHosts)
	}
}

// HostKeyAlgorithms limits the handshake to the pinned key types. Without it
// the server may offer a key type that was never pinned.
func (a Access) HostKeyAlgorithms() []string {
	var out []string
	for _, k := range (hostStore{path: a.KnownHosts}).keys(a.HostKeyAlias) {
		if k.Type() == ssh.KeyAlgoRSA {
			out = append(out, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
		}
		out = append(out, k.Type())
	}
	return out
}

// SSHOptions are the flags an external ssh needs to use this access.
func (a Access) SSHOptions(insecure bool) []string {
	opts := []string{"-i", a.KeyPath, "-o", "IdentitiesOnly=yes"}
	if insecure {
		return append(opts, "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null")
	}
	strict := "yes"
	if len((hostStore{path: a.KnownHosts}).keys(a.HostKeyAlias)) == 0 {
		strict = "accept-new"
	}
	return append(opts,
		"-o", "HostKeyAlias="+a.HostKeyAlias,
		"-o", "UserKnownHostsFile="+a.KnownHosts,
		"-o", "StrictHostKeyChecking="+strict)
}
