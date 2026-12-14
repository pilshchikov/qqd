package cloudssh

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// Dial opens an SSH connection, registering a key first when needed.
func (r *Resolver) Dial(ctx context.Context, spec Spec, port int, insecure bool) (*ssh.Client, Access, error) {
	if port == 0 {
		port = 22
	}
	acc, err := r.Ensure(ctx, spec)
	if err != nil {
		return nil, Access{}, err
	}
	deadline := time.Now().Add(r.Patience)
	for {
		client, err := dialOnce(acc, port, insecure)
		if err == nil {
			return client, acc, nil
		}
		if !acc.Fresh {
			// A cached key can be revoked and a cached address can go stale.
			// Registering again also reports an instance that is not running.
			r.Forget(spec)
			if acc, err = r.Ensure(ctx, spec); err != nil {
				return nil, Access{}, err
			}
			continue
		}
		rejected := strings.Contains(err.Error(), "unable to authenticate")
		if !rejected || time.Now().After(deadline) {
			return nil, Access{}, fmt.Errorf("SSH connect %s@%s: %w", acc.User, acc.Host, err)
		}
		select {
		case <-ctx.Done():
			return nil, Access{}, ctx.Err()
		case <-time.After(r.Retry):
		}
	}
}

func dialOnce(acc Access, port int, insecure bool) (*ssh.Client, error) {
	keyPEM, err := os.ReadFile(acc.KeyPath)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(keyPEM)
	if err != nil {
		return nil, err
	}
	cfg := &ssh.ClientConfig{
		User:              acc.User,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback:   acc.HostKeyCallback(),
		HostKeyAlgorithms: acc.HostKeyAlgorithms(),
		Timeout:           10 * time.Second,
	}
	if insecure {
		cfg.HostKeyCallback = ssh.InsecureIgnoreHostKey()
		cfg.HostKeyAlgorithms = nil
	}
	return ssh.Dial("tcp", net.JoinHostPort(acc.Host, strconv.Itoa(port)), cfg)
}
