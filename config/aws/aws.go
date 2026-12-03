// Package aws provides config.Provider implementations backed by AWS SSM
// Parameter Store and AWS Secrets Manager.
package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/fletchhq/fletch/config"
)

// SSMClient is the part of *ssm.Client the SSM provider uses.
type SSMClient interface {
	GetParametersByPath(ctx context.Context, in *ssm.GetParametersByPathInput, opts ...func(*ssm.Options)) (*ssm.GetParametersByPathOutput, error)
}

// SecretsManagerClient is the part of *secretsmanager.Client the Secrets
// Manager provider uses.
type SecretsManagerClient interface {
	GetSecretValue(ctx context.Context, in *secretsmanager.GetSecretValueInput, opts ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
}

// SSMOption configures NewSSMProvider.
type SSMOption func(*ssmProvider)

// WithKeyNormalizer rewrites each path segment of a parameter name, for
// example to turn "max-conns" into "max_conns". The default keeps names
// as they are; field matching already ignores case, _ and -.
func WithKeyNormalizer(fn func(segment string) string) SSMOption {
	return func(p *ssmProvider) { p.normalize = fn }
}

type ssmProvider struct {
	client    SSMClient
	path      string
	normalize func(string) string
}

// NewSSMProvider loads every parameter under path, recursively and
// decrypted. The path prefix is stripped and the rest of the name becomes
// nested keys: with path "/shop/prod", "/shop/prod/database/url" sets
// database.url. SecureString values are marked secret; StringList values
// stay comma-separated text, which list fields split.
func NewSSMProvider(client SSMClient, path string, opts ...SSMOption) config.Provider {
	p := &ssmProvider{client: client, path: "/" + strings.Trim(path, "/")}
	for _, o := range opts {
		o(p)
	}
	return p
}

func (p *ssmProvider) Name() string { return "aws-ssm" }

func (p *ssmProvider) Load(ctx context.Context) (map[string]any, error) {
	out := map[string]any{}
	pages := ssm.NewGetParametersByPathPaginator(p.client, &ssm.GetParametersByPathInput{
		Path:           &p.path,
		Recursive:      new(true),
		WithDecryption: new(true),
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("ssm GetParametersByPath %s: %w", p.path, err)
		}
		for _, param := range page.Parameters {
			if param.Name == nil || param.Value == nil {
				continue
			}
			rel := strings.TrimPrefix(*param.Name, p.path)
			if p.path == "/" {
				rel = *param.Name
			}
			var segs []string
			for _, s := range strings.Split(strings.Trim(rel, "/"), "/") {
				if p.normalize != nil {
					s = p.normalize(s)
				}
				segs = append(segs, s)
			}
			var val any = *param.Value
			if param.Type == ssmtypes.ParameterTypeSecureString {
				val = config.NewSecret(*param.Value)
			}
			if err := setPath(out, segs, val); err != nil {
				return nil, fmt.Errorf("ssm parameter %s: %w", *param.Name, err)
			}
		}
	}
	return out, nil
}

func setPath(m map[string]any, segs []string, val any) error {
	for i, s := range segs {
		if s == "" {
			return fmt.Errorf("empty name segment")
		}
		if i == len(segs)-1 {
			if _, ok := m[s].(map[string]any); ok {
				return fmt.Errorf("%s is both a value and a parent of other values", strings.Join(segs, "/"))
			}
			m[s] = val
			return nil
		}
		next, ok := m[s].(map[string]any)
		if !ok {
			if _, isVal := m[s]; isVal {
				return fmt.Errorf("%s is both a value and a parent of other values", strings.Join(segs[:i+1], "/"))
			}
			next = map[string]any{}
			m[s] = next
		}
		m = next
	}
	return nil
}

// SMOption configures NewSecretsManagerProvider.
type SMOption func(*smProvider)

// WithSecretMount merges the secret secretID under the dotted path
// instead of the default: the root for a JSON object, and the last /
// segment of the ID for any other value.
func WithSecretMount(secretID, path string) SMOption {
	return func(p *smProvider) { p.mounts[secretID] = path }
}

type smProvider struct {
	client SecretsManagerClient
	ids    []string
	mounts map[string]string
}

// NewSecretsManagerProvider loads each secret in order; later secrets
// override earlier ones. A JSON object secret becomes nested keys; any
// other value is one key. Every value is marked secret.
func NewSecretsManagerProvider(client SecretsManagerClient, secretIDs []string, opts ...SMOption) config.Provider {
	p := &smProvider{client: client, ids: secretIDs, mounts: map[string]string{}}
	for _, o := range opts {
		o(p)
	}
	return p
}

func (p *smProvider) Name() string { return "aws-secretsmanager" }

func (p *smProvider) Load(ctx context.Context) (map[string]any, error) {
	out := map[string]any{}
	for _, id := range p.ids {
		res, err := p.client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: &id})
		if err != nil {
			return nil, fmt.Errorf("secretsmanager GetSecretValue %s: %w", id, err)
		}
		var raw string
		switch {
		case res.SecretString != nil:
			raw = *res.SecretString
		case res.SecretBinary != nil:
			raw = string(res.SecretBinary)
		}
		mount, mounted := p.mounts[id]
		if obj := jsonObject(raw); obj != nil {
			mergeAt(out, mount, secretTree(obj).(map[string]any))
			continue
		}
		if !mounted {
			mount = id[strings.LastIndexAny(id, "/:")+1:]
		}
		segs := strings.Split(mount, ".")
		if err := setPath(out, segs, config.NewSecret(raw)); err != nil {
			return nil, fmt.Errorf("secret %s: %w", id, err)
		}
	}
	return out, nil
}

func jsonObject(raw string) map[string]any {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if dec.Decode(&obj) != nil || dec.More() {
		return nil
	}
	return obj
}

func mergeAt(out map[string]any, path string, obj map[string]any) {
	dst := out
	if path != "" {
		for _, s := range strings.Split(path, ".") {
			next, ok := dst[s].(map[string]any)
			if !ok {
				next = map[string]any{}
				dst[s] = next
			}
			dst = next
		}
	}
	for k, v := range obj {
		if sub, ok := v.(map[string]any); ok {
			if cur, ok := dst[k].(map[string]any); ok {
				mergeAt(cur, "", sub)
				continue
			}
		}
		dst[k] = v
	}
}

// secretTree wraps every scalar of a decoded JSON value in config.Secret.
func secretTree(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = secretTree(e)
		}
		return x
	case []any:
		for i, e := range x {
			x[i] = secretTree(e)
		}
		return x
	case nil:
		return nil
	case string:
		return config.NewSecret(x)
	case json.Number:
		return config.NewSecret(x.String())
	}
	return config.NewSecret(fmt.Sprint(v))
}
