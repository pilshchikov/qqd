package qqd

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type fetchedSecret struct {
	Service string `json:"service"`
	Env     string `json:"env"`
	ID      string `json:"id"`
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
	value   []byte
}

type secretGetter func(ctx context.Context, id string) (value []byte, version string, err error)

// errPermanent marks errors a retry cannot fix (missing secret, access denied).
type errPermanent struct{ error }

func runSecretsFetch(ctx context.Context, specPath string, check bool, stdout io.Writer) error {
	raw, err := os.ReadFile(specPath)
	if err != nil {
		return err
	}
	var spec secretSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return fmt.Errorf("spec %s: %w", specPath, err)
	}
	if !filepath.IsAbs(spec.Dir) {
		return fmt.Errorf("spec %s: dir must be absolute", specPath)
	}
	client := &http.Client{Timeout: 20 * time.Second}
	get, err := newSecretGetter(ctx, client, spec)
	if err != nil {
		return err
	}

	var results []fetchedSecret
	failed := 0
	for _, svc := range sortedKeys(spec.Services) {
		for _, env := range sortedKeys(spec.Services[svc]) {
			r := fetchedSecret{Service: svc, Env: env, ID: spec.Services[svc][env]}
			r.value, r.Version, err = getWithRetry(ctx, get, r.ID)
			if err != nil {
				r.Error = err.Error()
				failed++
			}
			results = append(results, r)
		}
	}

	if check {
		enc := json.NewEncoder(stdout)
		for _, r := range results {
			if err := enc.Encode(r); err != nil {
				return err
			}
		}
		return nil
	}
	if failed > 0 {
		var msgs []string
		for _, r := range results {
			if r.Error != "" {
				msgs = append(msgs, fmt.Sprintf("%s %s (%s): %s", r.Service, r.Env, r.ID, r.Error))
			}
		}
		return fmt.Errorf("%d of %d secrets failed, nothing written:\n  %s", failed, len(results), strings.Join(msgs, "\n  "))
	}
	if err := writeFetchedSecrets(spec, results); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "qqd: wrote %d secrets for %d services under %s\n", len(results), len(spec.Services), spec.Dir)
	return nil
}

func getWithRetry(ctx context.Context, get secretGetter, id string) ([]byte, string, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, "", ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * time.Second):
			}
		}
		v, ver, err := get(ctx, id)
		if err == nil {
			return v, ver, nil
		}
		lastErr = err
		var perm errPermanent
		if errors.As(err, &perm) {
			break
		}
	}
	return nil, "", lastErr
}

// Service dirs and files are world-readable because containers may run as any
// user. The 0700 parents keep other host users out. Rename keeps a running
// container from seeing a half-written file.
func writeFetchedSecrets(spec secretSpec, results []fetchedSecret) error {
	root := spec.GID > 0 && os.Geteuid() == 0
	parentMode, projectMode, revsMode := os.FileMode(0o700), os.FileMode(0o700), os.FileMode(0o600)
	if root {
		parentMode, projectMode, revsMode = 0o755, 0o710, 0o640
	}
	for _, d := range []string{filepath.Dir(filepath.Dir(spec.Dir)), filepath.Dir(spec.Dir), spec.Dir} {
		mode := parentMode
		if d == spec.Dir {
			mode = projectMode
		}
		if err := os.MkdirAll(d, mode); err != nil {
			return err
		}
		if err := os.Chmod(d, mode); err != nil {
			return err
		}
	}
	if root {
		if err := os.Chown(spec.Dir, 0, spec.GID); err != nil {
			return err
		}
	}
	byService := map[string][]fetchedSecret{}
	for _, r := range results {
		byService[r.Service] = append(byService[r.Service], r)
	}
	revs := map[string]string{}
	for svc, items := range byService {
		svcDir := filepath.Join(spec.Dir, svc)
		if err := os.MkdirAll(svcDir, 0o755); err != nil {
			return err
		}
		if err := os.Chmod(svcDir, 0o755); err != nil {
			return err
		}
		if root {
			if err := setContainerFileLabel(svcDir); err != nil {
				return err
			}
		}
		keep := map[string]bool{}
		h := sha256.New()
		for _, r := range items {
			if err := writeFileAtomic(filepath.Join(svcDir, r.Env), r.value); err != nil {
				return err
			}
			if root {
				if err := setContainerFileLabel(filepath.Join(svcDir, r.Env)); err != nil {
					return err
				}
			}
			keep[r.Env] = true
			fmt.Fprintf(h, "%s=%s@%s\n", r.Env, r.ID, r.Version)
		}
		revs[svc] = hex.EncodeToString(h.Sum(nil))[:12]
		entries, err := os.ReadDir(svcDir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !keep[e.Name()] {
				_ = os.RemoveAll(filepath.Join(svcDir, e.Name()))
			}
		}
	}
	entries, err := os.ReadDir(spec.Dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() && byService[e.Name()] == nil {
			_ = os.RemoveAll(filepath.Join(spec.Dir, e.Name()))
		}
	}
	revJSON, err := json.Marshal(revs)
	if err != nil {
		return err
	}
	revsPath := filepath.Join(spec.Dir, secretsRevsFile)
	if err := writeFileAtomicMode(revsPath, revJSON, revsMode); err != nil {
		return err
	}
	if root {
		return os.Chown(revsPath, 0, spec.GID)
	}
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	return writeFileAtomicMode(path, data, 0o444)
}

func writeFileAtomicMode(path string, data []byte, mode os.FileMode) error {
	tmp := fmt.Sprintf("%s.tmp-%d", path, os.Getpid())
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func newSecretGetter(ctx context.Context, client *http.Client, spec secretSpec) (secretGetter, error) {
	switch spec.Store {
	case "aws":
		if spec.Region == "" {
			return nil, errors.New("spec: aws store needs a region")
		}
		creds, err := awsCredentials(ctx, client)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, id string) ([]byte, string, error) {
			return awsGetSecret(ctx, client, creds, spec.Region, id, time.Now())
		}, nil
	case "gcp":
		if spec.GCPProject == "" {
			return nil, errors.New("spec: gcp store needs a project")
		}
		token, err := gcpAccessToken(ctx, client)
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, id string) ([]byte, string, error) {
			return gcpGetSecret(ctx, client, token, spec.GCPProject, id)
		}, nil
	case "host":
		if !filepath.IsAbs(spec.StoreDir) {
			return nil, errors.New("spec: host store needs an absolute store_dir")
		}
		return func(_ context.Context, id string) ([]byte, string, error) {
			return hostGetSecret(spec.StoreDir, id)
		}, nil
	}
	return nil, fmt.Errorf("spec: unknown store %q", spec.Store)
}

func hostGetSecret(dir, id string) ([]byte, string, error) {
	if !secretNameRe.MatchString(id) {
		return nil, "", errPermanent{fmt.Errorf("host: %q is not a valid secret name", id)}
	}
	b, err := os.ReadFile(filepath.Join(dir, id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", errPermanent{fmt.Errorf("host: %s is not in %s, run qqd secrets push", id, dir)}
	}
	if err != nil {
		return nil, "", errPermanent{fmt.Errorf("host: %w", err)}
	}
	return b, hostSecretVersion(b), nil
}

// Matches `sha256sum | cut -c1-16`, which push and status run on the host.
func hostSecretVersion(b []byte) string { return sha256Hex(b)[:16] }

type awsCreds struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// awsCredentials takes AWS_ACCESS_KEY_ID from the environment when set, else
// the EC2 instance role through IMDSv2.
func awsCredentials(ctx context.Context, client *http.Client) (awsCreds, error) {
	if id := os.Getenv("AWS_ACCESS_KEY_ID"); id != "" {
		return awsCreds{AccessKeyID: id, SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"), SessionToken: os.Getenv("AWS_SESSION_TOKEN")}, nil
	}
	base := envOr("QQD_IMDS_ENDPOINT", "http://169.254.169.254")
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, base+"/latest/api/token", nil)
	req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "300")
	token, status, err := doRead(client, req)
	if err != nil || status != http.StatusOK {
		return awsCreds{}, fmt.Errorf("aws: IMDSv2 token: %s", statusOrErr(status, err))
	}
	imdsGet := func(path string) (string, int, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		req.Header.Set("X-aws-ec2-metadata-token", string(token))
		b, status, err := doRead(client, req)
		return string(b), status, err
	}
	roles, status, err := imdsGet("/latest/meta-data/iam/security-credentials/")
	if status == http.StatusNotFound {
		return awsCreds{}, errors.New("aws: this instance has no IAM role attached")
	}
	if err != nil || status != http.StatusOK {
		return awsCreds{}, fmt.Errorf("aws: instance role: %s", statusOrErr(status, err))
	}
	role := strings.TrimSpace(strings.SplitN(roles, "\n", 2)[0])
	body, status, err := imdsGet("/latest/meta-data/iam/security-credentials/" + role)
	if err != nil || status != http.StatusOK {
		return awsCreds{}, fmt.Errorf("aws: credentials for role %s: %s", role, statusOrErr(status, err))
	}
	var c struct {
		Code            string
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string
		Token           string
	}
	if err := json.Unmarshal([]byte(body), &c); err != nil {
		return awsCreds{}, fmt.Errorf("aws: credentials for role %s: %w", role, err)
	}
	if c.Code != "Success" {
		return awsCreds{}, fmt.Errorf("aws: credentials for role %s: %s", role, c.Code)
	}
	return awsCreds{AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.Token}, nil
}

func awsGetSecret(ctx context.Context, client *http.Client, creds awsCreds, region, id string, now time.Time) ([]byte, string, error) {
	endpoint := envOr("QQD_AWS_SECRETSMANAGER_ENDPOINT", "https://secretsmanager."+region+".amazonaws.com")
	body, _ := json.Marshal(map[string]string{"SecretId": id})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/", bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "secretsmanager.GetSecretValue")
	signAWSv4(req, body, creds, region, "secretsmanager", now)
	resp, status, err := doRead(client, req)
	if err != nil {
		return nil, "", err
	}
	if status != http.StatusOK {
		var e struct {
			Type     string `json:"__type"`
			Message  string `json:"message"`
			MessageU string `json:"Message"`
		}
		_ = json.Unmarshal(resp, &e)
		msg := strings.TrimSpace(e.Type[strings.LastIndex(e.Type, "#")+1:] + ": " + e.Message + e.MessageU)
		if msg == ":" {
			msg = http.StatusText(status)
		}
		err := fmt.Errorf("aws: %s", msg)
		if status >= 400 && status < 500 && status != http.StatusTooManyRequests {
			return nil, "", errPermanent{err}
		}
		return nil, "", err
	}
	var out struct {
		SecretString *string
		SecretBinary []byte
		VersionID    string `json:"VersionId"`
	}
	if err := json.Unmarshal(resp, &out); err != nil {
		return nil, "", fmt.Errorf("aws: decode GetSecretValue: %w", err)
	}
	if out.SecretString != nil {
		return []byte(*out.SecretString), out.VersionID, nil
	}
	return out.SecretBinary, out.VersionID, nil
}

// signAWSv4 signs every header already on the request plus Host and X-Amz-Date.
func signAWSv4(req *http.Request, body []byte, c awsCreds, region, service string, t time.Time) {
	amzDate := t.UTC().Format("20060102T150405Z")
	date := amzDate[:8]
	req.Header.Set("X-Amz-Date", amzDate)
	if c.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", c.SessionToken)
	}
	host := req.URL.Host
	headers := map[string]string{"host": host}
	for k, v := range req.Header {
		headers[strings.ToLower(k)] = strings.Join(strings.Fields(strings.Join(v, ",")), " ")
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	payloadHash := sha256Hex(body)
	canonical := strings.Join([]string{req.Method, path, awsCanonicalQuery(req.URL.Query()), canonHeaders.String(), signed, payloadHash}, "\n")
	scope := date + "/" + region + "/" + service + "/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonical))
	k := hmacSHA256([]byte("AWS4"+c.SecretAccessKey), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", c.AccessKeyID, scope, signed, sig))
}

func awsCanonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string{}, q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			parts = append(parts, awsURIEncode(k)+"="+awsURIEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func awsURIEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// gcpAccessToken takes QQD_GCP_ACCESS_TOKEN when set, else the VM's attached
// service account from the metadata server.
func gcpAccessToken(ctx context.Context, client *http.Client) (string, error) {
	if t := os.Getenv("QQD_GCP_ACCESS_TOKEN"); t != "" {
		return t, nil
	}
	host := envOr("GCE_METADATA_HOST", "metadata.google.internal")
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+"/computeMetadata/v1/instance/service-accounts/default/token", nil)
	req.Header.Set("Metadata-Flavor", "Google")
	body, status, err := doRead(client, req)
	if status == http.StatusNotFound {
		return "", errors.New("gcp: this VM has no service account attached")
	}
	if err != nil || status != http.StatusOK {
		return "", fmt.Errorf("gcp: metadata token: %s", statusOrErr(status, err))
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return "", errors.New("gcp: metadata token response has no access_token")
	}
	return tok.AccessToken, nil
}

func gcpGetSecret(ctx context.Context, client *http.Client, token, project, id string) ([]byte, string, error) {
	endpoint := envOr("QQD_GCP_SECRETMANAGER_ENDPOINT", "https://secretmanager.googleapis.com")
	u := fmt.Sprintf("%s/v1/projects/%s/secrets/%s/versions/latest:access", endpoint, url.PathEscape(project), url.PathEscape(id))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	body, status, err := doRead(client, req)
	if err != nil {
		return nil, "", err
	}
	if status != http.StatusOK {
		var e struct {
			Error struct {
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &e)
		err := fmt.Errorf("gcp: %s: %s", e.Error.Status, e.Error.Message)
		if e.Error.Status == "" {
			err = fmt.Errorf("gcp: %s", http.StatusText(status))
		}
		if status >= 400 && status < 500 && status != http.StatusTooManyRequests {
			return nil, "", errPermanent{err}
		}
		return nil, "", err
	}
	var out struct {
		Name    string `json:"name"`
		Payload struct {
			Data string `json:"data"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, "", fmt.Errorf("gcp: decode access response: %w", err)
	}
	value, err := base64.StdEncoding.DecodeString(out.Payload.Data)
	if err != nil {
		return nil, "", fmt.Errorf("gcp: decode payload: %w", err)
	}
	return value, out.Name[strings.LastIndex(out.Name, "/")+1:], nil
}

func doRead(client *http.Client, req *http.Request) ([]byte, int, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return b, resp.StatusCode, err
}

func statusOrErr(status int, err error) string {
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("HTTP %d", status)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
