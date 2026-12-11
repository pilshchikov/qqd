package qqd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pilshchikov/qqd/internal/cloudssh"
)

func loadCloudConfig(t *testing.T, target string) (ProjectConfig, error) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "app.conf")
	text := `
name = "shop"
services { web { image = "nginx:1.27" } }
targets { edge {
` + target + `
} }
`
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return loadProjectConfig([]string{path}, dir)
}

func TestCloudTargetNeedsNoHostOrKey(t *testing.T) {
	cfg, err := loadCloudConfig(t, `
user = "ops"
cloud { provider = "GCloud", instance = "edge-vm", zone = "zone-b", key_ttl = "15m" }`)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	target := cfg.Targets["edge"]
	if target.Host != "edge-vm" {
		t.Fatalf("output should name the instance when host is unset, got %q", target.Host)
	}
	spec := cloudSpec(target)
	if spec.Provider != "gcloud" || spec.Host != "" || spec.KeyTTL != 15*time.Minute || spec.User != "ops" {
		t.Fatalf("unexpected spec: %+v", spec)
	}
}

func TestCloudTargetKeepsAnExplicitHost(t *testing.T) {
	cfg, err := loadCloudConfig(t, `
host = "198.51.100.4"
user = "ops"
cloud { provider = "aws", instance = "i-0f00", region = "moon-1" }`)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if spec := cloudSpec(cfg.Targets["edge"]); spec.Host != "198.51.100.4" || spec.Region != "moon-1" {
		t.Fatalf("unexpected spec: %+v", spec)
	}
}

func TestCloudTargetRejectsBadCombinations(t *testing.T) {
	cases := map[string]string{
		"not both": `host = "198.51.100.4", user = "ops", ssh_key = "~/k", cloud { provider = "aws", instance = "i-0f00" }`,
		"local":    `host = "local", cloud { provider = "aws", instance = "i-0f00" }`,
		"zone":     `user = "ops", cloud { provider = "gcloud", instance = "edge-vm" }`,
		"provider": `user = "ops", cloud { provider = "nimbus", instance = "edge-vm" }`,
		"key_ttl":  `user = "ops", cloud { provider = "aws", instance = "i-0f00", key_ttl = "soon" }`,
		"host":     `user = "ops"`,
	}
	for word, target := range cases {
		if _, err := loadCloudConfig(t, target); err == nil || !strings.Contains(err.Error(), word) {
			t.Errorf("%s: want an error naming it, got %v", word, err)
		}
	}
}

func TestSyncUploadUsesCloudAccess(t *testing.T) {
	tmp := t.TempDir()
	cfg := ProjectConfig{Sync: "upload", InvocationWD: tmp}
	eff := EffectiveTarget{
		Target: TargetConfig{
			Name:    "edge",
			Host:    "edge-vm",
			User:    "ops",
			RepoDir: "/srv/shop",
			Cloud:   CloudConfig{Provider: "gcloud", Instance: "edge-vm", Zone: "zone-b"},
		},
		Services: map[string]ServiceConfig{},
	}
	localExec := newMockExecutor("local")
	targetExec := newMockExecutor("target")
	asked := 0
	app := &App{
		ExecFactory: mockFactory{local: localExec, targets: map[string]*mockExecutor{"edge": targetExec}},
		Stdout:      io.Discard,
		CloudAccess: func(context.Context, TargetConfig) (cloudssh.Access, error) {
			asked++
			return cloudssh.Access{
				Host: "198.51.100.9", User: "ops_profile", KeyPath: "/cache/key",
				HostKeyAlias: "vm-77", KnownHosts: filepath.Join(tmp, "known_hosts"),
			}, nil
		},
	}

	if err := app.syncUpload(context.Background(), cfg, eff, nil, targetExec); err != nil {
		t.Fatalf("syncUpload: %v", err)
	}
	rsyncCmd := localExec.commands[len(localExec.commands)-1]
	for _, want := range []string{"-i /cache/key", "HostKeyAlias=vm-77", "ops_profile@198.51.100.9:/srv/shop/"} {
		if !strings.Contains(rsyncCmd, want) {
			t.Fatalf("rsync must use the cloud access, missing %q: %s", want, rsyncCmd)
		}
	}
	if asked != 1 {
		t.Fatalf("access must be requested right before the upload, got %d requests", asked)
	}
}
