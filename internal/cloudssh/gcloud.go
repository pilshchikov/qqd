package cloudssh

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

type gcloudCLI struct {
	spec Spec
	run  Runner
}

func (g gcloudCLI) project() []string {
	if g.spec.Project == "" {
		return nil
	}
	return []string{"--project", g.spec.Project}
}

func (g gcloudCLI) instanceArgs(verb ...string) []string {
	args := append([]string{"compute", "instances"}, verb...)
	args = append(args, g.spec.Instance, "--zone", g.spec.Zone)
	return append(args, g.project()...)
}

type metadataItems struct {
	Items []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	} `json:"items"`
}

func (m metadataItems) asMap() map[string]string {
	out := map[string]string{}
	for _, it := range m.Items {
		out[it.Key] = it.Value
	}
	return out
}

func (g gcloudCLI) describe(ctx context.Context) (instance, error) {
	out, err := g.run(ctx, "gcloud", append(g.instanceArgs("describe"), "--format=json")...)
	if err != nil {
		return instance{}, err
	}
	var d struct {
		ID                string        `json:"id"`
		Status            string        `json:"status"`
		Metadata          metadataItems `json:"metadata"`
		NetworkInterfaces []struct {
			NetworkIP     string `json:"networkIP"`
			AccessConfigs []struct {
				NatIP string `json:"natIP"`
			} `json:"accessConfigs"`
		} `json:"networkInterfaces"`
	}
	if err := json.Unmarshal(out, &d); err != nil {
		return instance{}, fmt.Errorf("cloud: parse gcloud instance: %w", err)
	}
	inst := instance{ID: d.ID, State: d.Status, Running: d.Status == "RUNNING", Metadata: d.Metadata.asMap()}
	if len(d.NetworkInterfaces) > 0 {
		nic := d.NetworkInterfaces[0]
		inst.Internal = nic.NetworkIP
		if len(nic.AccessConfigs) > 0 {
			inst.External = nic.AccessConfigs[0].NatIP
		}
	}
	return inst, nil
}

func (g gcloudCLI) alias(inst instance) string { return "gce-" + inst.ID }

// osLogin reports whether the VM takes keys from the account's login profile
// instead of its metadata. The instance setting wins over the project one.
func (g gcloudCLI) osLogin(ctx context.Context, inst instance) (bool, error) {
	if v, ok := inst.Metadata["enable-oslogin"]; ok {
		return strings.EqualFold(v, "true"), nil
	}
	args := append([]string{"compute", "project-info", "describe", "--format=json(commonInstanceMetadata.items)"}, g.project()...)
	out, err := g.run(ctx, "gcloud", args...)
	if err != nil {
		return false, err
	}
	var d struct {
		Common metadataItems `json:"commonInstanceMetadata"`
	}
	if err := json.Unmarshal(out, &d); err != nil {
		return false, fmt.Errorf("cloud: parse gcloud project metadata: %w", err)
	}
	return strings.EqualFold(d.Common.asMap()["enable-oslogin"], "true"), nil
}

func (g gcloudCLI) authorize(ctx context.Context, inst instance, gr grant) (string, time.Time, error) {
	expires := gr.Now.Add(gr.TTL)
	viaProfile, err := g.osLogin(ctx, inst)
	if err != nil {
		return "", time.Time{}, err
	}
	if viaProfile {
		user, err := g.addProfileKey(ctx, gr)
		return user, expires, err
	}
	return gr.User, expires, g.addInstanceKey(ctx, inst, gr, expires)
}

func (g gcloudCLI) addProfileKey(ctx context.Context, gr grant) (string, error) {
	args := []string{"compute", "os-login", "ssh-keys", "add",
		"--key-file=" + gr.PubFile, fmt.Sprintf("--ttl=%ds", int(gr.TTL.Seconds())), "--format=json"}
	out, err := g.run(ctx, "gcloud", append(args, g.project()...)...)
	if err != nil {
		return "", err
	}
	var d struct {
		LoginProfile struct {
			PosixAccounts []struct {
				Username string `json:"username"`
				Primary  bool   `json:"primary"`
			} `json:"posixAccounts"`
		} `json:"loginProfile"`
	}
	if err := json.Unmarshal(out, &d); err != nil {
		return "", fmt.Errorf("cloud: parse gcloud login profile: %w", err)
	}
	accounts := d.LoginProfile.PosixAccounts
	if len(accounts) == 0 {
		return "", fmt.Errorf("cloud: gcloud login profile has no POSIX account")
	}
	user := accounts[0].Username
	for _, a := range accounts {
		if a.Primary {
			user = a.Username
		}
	}
	return user, nil
}

// addInstanceKey writes the key to this one instance, never project-wide,
// and replaces the key this resolver registered before.
func (g gcloudCLI) addInstanceKey(ctx context.Context, inst instance, gr grant, expires time.Time) error {
	var lines []string
	for _, line := range strings.Split(inst.Metadata["ssh-keys"], "\n") {
		line = strings.TrimSpace(line)
		if line == "" || (gr.PrevPub != "" && strings.Contains(line, gr.PrevPub)) {
			continue
		}
		lines = append(lines, line)
	}
	note, _ := json.Marshal(struct {
		UserName string `json:"userName"`
		ExpireOn string `json:"expireOn"`
	}{gr.User, expires.UTC().Format("2006-01-02T15:04:05+0000")})
	lines = append(lines, fmt.Sprintf("%s:%s google-ssh %s", gr.User, gr.Pub, note))

	tmp, err := os.CreateTemp("", "ssh-keys-*")
	if err != nil {
		return fmt.Errorf("cloud: write key list: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(strings.Join(lines, "\n") + "\n")
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("cloud: write key list: %w", err)
	}
	_, err = g.run(ctx, "gcloud", append(g.instanceArgs("add-metadata"), "--metadata-from-file=ssh-keys="+tmp.Name())...)
	return err
}

func (g gcloudCLI) hostKeys(ctx context.Context) []string {
	out, err := g.run(ctx, "gcloud", append(g.instanceArgs("get-guest-attributes"), "--query-path=hostkeys/", "--format=json")...)
	if err != nil {
		return nil
	}
	var attrs []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	if json.Unmarshal(out, &attrs) != nil {
		return nil
	}
	var keys []string
	for _, a := range attrs {
		keys = append(keys, a.Key+" "+a.Value)
	}
	return keys
}
