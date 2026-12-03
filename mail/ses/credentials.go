package ses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// AWSCredentials are AWS access credentials. SessionToken is set for temporary
// credentials. A zero Expires means the credentials do not expire.
type AWSCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expires         time.Time
}

// ErrNoCredentials is returned when no provider in a chain has credentials.
var ErrNoCredentials = errors.New("ses: no AWS credentials found")

// CredentialsProvider supplies credentials, refreshing them as needed.
type CredentialsProvider interface {
	Retrieve(ctx context.Context) (AWSCredentials, error)
}

// CredentialsProviderFunc adapts a function to a CredentialsProvider.
type CredentialsProviderFunc func(ctx context.Context) (AWSCredentials, error)

// Retrieve calls f.
func (f CredentialsProviderFunc) Retrieve(ctx context.Context) (AWSCredentials, error) { return f(ctx) }

// StaticCredentials returns a provider for fixed credentials.
func StaticCredentials(accessKey, secretKey, sessionToken string) CredentialsProvider {
	return CredentialsProviderFunc(func(context.Context) (AWSCredentials, error) {
		if accessKey == "" || secretKey == "" {
			return AWSCredentials{}, ErrNoCredentials
		}
		return AWSCredentials{AccessKeyID: accessKey, SecretAccessKey: secretKey, SessionToken: sessionToken}, nil
	})
}

// EnvCredentials reads AWS_ACCESS_KEY_ID (or AWS_ACCESS_KEY),
// AWS_SECRET_ACCESS_KEY (or AWS_SECRET_KEY) and AWS_SESSION_TOKEN.
func EnvCredentials() CredentialsProvider {
	return CredentialsProviderFunc(func(context.Context) (AWSCredentials, error) {
		c := AWSCredentials{
			AccessKeyID:     firstEnv("AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY"),
			SecretAccessKey: firstEnv("AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY"),
			SessionToken:    os.Getenv("AWS_SESSION_TOKEN"),
		}
		if c.AccessKeyID == "" || c.SecretAccessKey == "" {
			return AWSCredentials{}, ErrNoCredentials
		}
		return c, nil
	})
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

type credentialDoc struct {
	AccessKeyID     string `json:"AccessKeyId"`
	SecretAccessKey string `json:"SecretAccessKey"`
	Token           string `json:"Token"`
	Expiration      string `json:"Expiration"`
	Code            string `json:"Code"`
	Message         string `json:"Message"`
}

func (d credentialDoc) credentials() (AWSCredentials, error) {
	if d.Code != "" && d.Code != "Success" {
		return AWSCredentials{}, fmt.Errorf("ses: credential service: %s %s", d.Code, d.Message)
	}
	if d.AccessKeyID == "" || d.SecretAccessKey == "" {
		return AWSCredentials{}, ErrNoCredentials
	}
	c := AWSCredentials{AccessKeyID: d.AccessKeyID, SecretAccessKey: d.SecretAccessKey, SessionToken: d.Token}
	if d.Expiration != "" {
		if t, err := time.Parse(time.RFC3339, d.Expiration); err == nil {
			c.Expires = t
		}
	}
	return c, nil
}

func fetchCredentialDoc(ctx context.Context, client *http.Client, req *http.Request) (credentialDoc, error) {
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return credentialDoc{}, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return credentialDoc{}, fmt.Errorf("ses: credential service answered %d", resp.StatusCode)
	}
	var d credentialDoc
	if err := json.Unmarshal(b, &d); err != nil {
		return credentialDoc{}, fmt.Errorf("ses: decode credentials: %w", err)
	}
	return d, nil
}

const ecsHost = "http://169.254.170.2"

// ContainerCredentials reads ECS task-role credentials from
// AWS_CONTAINER_CREDENTIALS_RELATIVE_URI or AWS_CONTAINER_CREDENTIALS_FULL_URI
// (with AWS_CONTAINER_AUTHORIZATION_TOKEN when set). A nil client uses a
// client with a short timeout.
func ContainerCredentials(client *http.Client) CredentialsProvider {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return CredentialsProviderFunc(func(ctx context.Context) (AWSCredentials, error) {
		var target string
		switch {
		case os.Getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI") != "":
			target = ecsHost + os.Getenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI")
		case os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI") != "":
			target = os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI")
		default:
			return AWSCredentials{}, ErrNoCredentials
		}
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			return AWSCredentials{}, err
		}
		token := os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN")
		if f := os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"); f != "" {
			if b, err := os.ReadFile(f); err == nil {
				token = strings.TrimSpace(string(b))
			}
		}
		if token != "" {
			req.Header.Set("Authorization", token)
		}
		d, err := fetchCredentialDoc(ctx, client, req)
		if err != nil {
			return AWSCredentials{}, err
		}
		return d.credentials()
	})
}

const imdsHost = "http://169.254.169.254"

// IMDSCredentials reads EC2 instance-profile credentials through IMDSv2. An
// empty endpoint uses the standard link-local address; AWS_EC2_METADATA_DISABLED=true
// turns it off.
func IMDSCredentials(endpoint string, client *http.Client) CredentialsProvider {
	if endpoint == "" {
		endpoint = imdsHost
	}
	endpoint = strings.TrimRight(endpoint, "/")
	if client == nil {
		client = &http.Client{Timeout: time.Second}
	}
	return CredentialsProviderFunc(func(ctx context.Context) (AWSCredentials, error) {
		if strings.EqualFold(os.Getenv("AWS_EC2_METADATA_DISABLED"), "true") {
			return AWSCredentials{}, ErrNoCredentials
		}
		tokReq, err := http.NewRequest(http.MethodPut, endpoint+"/latest/api/token", nil)
		if err != nil {
			return AWSCredentials{}, err
		}
		tokReq.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "21600")
		resp, err := client.Do(tokReq.WithContext(ctx))
		if err != nil {
			return AWSCredentials{}, fmt.Errorf("%w: imds: %v", ErrNoCredentials, err)
		}
		tokBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return AWSCredentials{}, fmt.Errorf("%w: imds token status %d", ErrNoCredentials, resp.StatusCode)
		}
		token := strings.TrimSpace(string(tokBytes))
		get := func(path string) (*http.Request, error) {
			r, err := http.NewRequest(http.MethodGet, endpoint+path, nil)
			if err != nil {
				return nil, err
			}
			r.Header.Set("X-aws-ec2-metadata-token", token)
			return r, nil
		}
		listReq, err := get("/latest/meta-data/iam/security-credentials/")
		if err != nil {
			return AWSCredentials{}, err
		}
		resp, err = client.Do(listReq.WithContext(ctx))
		if err != nil {
			return AWSCredentials{}, err
		}
		roleBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		role := strings.TrimSpace(strings.SplitN(string(roleBytes), "\n", 2)[0])
		if resp.StatusCode/100 != 2 || role == "" {
			return AWSCredentials{}, ErrNoCredentials
		}
		credReq, err := get("/latest/meta-data/iam/security-credentials/" + role)
		if err != nil {
			return AWSCredentials{}, err
		}
		d, err := fetchCredentialDoc(ctx, client, credReq)
		if err != nil {
			return AWSCredentials{}, err
		}
		return d.credentials()
	})
}

// ChainCredentials tries each provider in order and returns the first
// success. A provider answering ErrNoCredentials is skipped; any other error
// is remembered and returned if no later provider succeeds.
func ChainCredentials(providers ...CredentialsProvider) CredentialsProvider {
	return CredentialsProviderFunc(func(ctx context.Context) (AWSCredentials, error) {
		var last error
		for _, p := range providers {
			c, err := p.Retrieve(ctx)
			if err == nil {
				return c, nil
			}
			if !errors.Is(err, ErrNoCredentials) {
				last = err
			}
		}
		if last != nil {
			return AWSCredentials{}, last
		}
		return AWSCredentials{}, ErrNoCredentials
	})
}

// DefaultCredentials is the AWS chain: environment variables, ECS container
// credentials, then EC2 IMDSv2.
func DefaultCredentials() CredentialsProvider {
	return ChainCredentials(EnvCredentials(), ContainerCredentials(nil), IMDSCredentials("", nil))
}

// CachedCredentials wraps p so credentials are reused until shortly before
// they expire. Credentials without an expiry are cached for good.
func CachedCredentials(p CredentialsProvider) CredentialsProvider {
	return &cachedProvider{src: p, now: time.Now, skew: 5 * time.Minute}
}

type cachedProvider struct {
	src  CredentialsProvider
	now  func() time.Time
	skew time.Duration

	mu  sync.Mutex
	cur AWSCredentials
	ok  bool
}

func (c *cachedProvider) Retrieve(ctx context.Context) (AWSCredentials, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ok && (c.cur.Expires.IsZero() || c.now().Add(c.skew).Before(c.cur.Expires)) {
		return c.cur, nil
	}
	cred, err := c.src.Retrieve(ctx)
	if err != nil {
		return AWSCredentials{}, err
	}
	c.cur, c.ok = cred, true
	return cred, nil
}
