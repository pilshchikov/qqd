package cloudssh

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// pushedKeyLifetime is how long the provider keeps a pushed key valid for
// new logins. It is fixed on their side.
const pushedKeyLifetime = 60 * time.Second

type awsCLI struct {
	spec Spec
	run  Runner
}

func (a awsCLI) args(args ...string) []string {
	if a.spec.Region != "" {
		args = append(args, "--region", a.spec.Region)
	}
	if a.spec.Profile != "" {
		args = append(args, "--profile", a.spec.Profile)
	}
	return append(args, "--output", "json")
}

func (a awsCLI) describe(ctx context.Context) (instance, error) {
	out, err := a.run(ctx, "aws", a.args("ec2", "describe-instances", "--instance-ids", a.spec.Instance)...)
	if err != nil {
		return instance{}, err
	}
	var d struct {
		Reservations []struct {
			Instances []struct {
				InstanceID string `json:"InstanceId"`
				State      struct {
					Name string `json:"Name"`
				} `json:"State"`
				PrivateIP string `json:"PrivateIpAddress"`
				PublicIP  string `json:"PublicIpAddress"`
			} `json:"Instances"`
		} `json:"Reservations"`
	}
	if err := json.Unmarshal(out, &d); err != nil {
		return instance{}, fmt.Errorf("cloud: parse aws instance: %w", err)
	}
	if len(d.Reservations) == 0 || len(d.Reservations[0].Instances) == 0 {
		return instance{}, fmt.Errorf("cloud: aws instance %s not found", a.spec.Instance)
	}
	i := d.Reservations[0].Instances[0]
	return instance{
		ID: i.InstanceID, State: i.State.Name, Running: i.State.Name == "running",
		Internal: i.PrivateIP, External: i.PublicIP,
	}, nil
}

func (a awsCLI) alias(inst instance) string { return "ec2-" + inst.ID }

func (a awsCLI) authorize(ctx context.Context, inst instance, g grant) (string, time.Time, error) {
	out, err := a.run(ctx, "aws", a.args("ec2-instance-connect", "send-ssh-public-key",
		"--instance-id", inst.ID, "--instance-os-user", g.User, "--ssh-public-key", "file://"+g.PubFile)...)
	if err != nil {
		return "", time.Time{}, err
	}
	var d struct {
		Success bool `json:"Success"`
	}
	if err := json.Unmarshal(out, &d); err != nil || !d.Success {
		return "", time.Time{}, fmt.Errorf("cloud: aws did not accept the key for instance %s", inst.ID)
	}
	return g.User, g.Now.Add(pushedKeyLifetime), nil
}

func (a awsCLI) hostKeys(context.Context) []string { return nil }
