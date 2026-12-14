package qqd

import (
	"context"
	"sync"
	"time"

	"github.com/pilshchikov/qqd/internal/cloudssh"
)

var (
	cloudResolverOnce sync.Once
	cloudResolver     *cloudssh.Resolver
	cloudResolverErr  error
)

func sharedCloudResolver() (*cloudssh.Resolver, error) {
	cloudResolverOnce.Do(func() {
		cloudResolver, cloudResolverErr = cloudssh.NewResolver("qqd")
	})
	return cloudResolver, cloudResolverErr
}

// cloudSpec maps a target onto the cloud VM it names. An unparsable key_ttl
// becomes a negative duration so Validate rejects it.
func cloudSpec(t TargetConfig) cloudssh.Spec {
	ttl := time.Duration(0)
	if t.Cloud.KeyTTL != "" {
		d, err := time.ParseDuration(t.Cloud.KeyTTL)
		if err != nil {
			d = -1
		}
		ttl = d
	}
	host := t.Host
	if host == t.Cloud.Instance {
		host = ""
	}
	return cloudssh.Spec{
		Provider: t.Cloud.Provider,
		Instance: t.Cloud.Instance,
		Zone:     t.Cloud.Zone,
		Project:  t.Cloud.Project,
		Region:   t.Cloud.Region,
		Profile:  t.Cloud.Profile,
		Address:  t.Cloud.Address,
		KeyTTL:   ttl,
		Host:     host,
		User:     t.User,
	}
}

// cloudAccess returns current SSH access for a cloud target, renewing the
// key when it is close to expiry.
func (a *App) cloudAccess(ctx context.Context, t TargetConfig) (cloudssh.Access, error) {
	if a.CloudAccess != nil {
		return a.CloudAccess(ctx, t)
	}
	r, err := sharedCloudResolver()
	if err != nil {
		return cloudssh.Access{}, err
	}
	return r.Ensure(ctx, cloudSpec(t))
}

// newCloudSSHExecutor connects to a cloud target. Registering a key through
// the provider CLI can take a while, hence the generous timeout.
func newCloudSSHExecutor(t TargetConfig) (*SSHExecutor, error) {
	r, err := sharedCloudResolver()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client, acc, err := r.Dial(ctx, cloudSpec(t), t.SSHPort, t.InsecureHostKey)
	if err != nil {
		return nil, err
	}
	return &SSHExecutor{client: client, user: acc.User, host: acc.Host}, nil
}
