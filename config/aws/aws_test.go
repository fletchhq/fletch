package aws_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/fletchhq/fletch/config"
	cfgaws "github.com/fletchhq/fletch/config/aws"
)

var (
	_ cfgaws.SSMClient            = (*ssm.Client)(nil)
	_ cfgaws.SecretsManagerClient = (*secretsmanager.Client)(nil)
)

type fakeSSM struct {
	pages [][]ssmtypes.Parameter
	calls []*ssm.GetParametersByPathInput
	err   error
}

func (f *fakeSSM) GetParametersByPath(_ context.Context, in *ssm.GetParametersByPathInput, _ ...func(*ssm.Options)) (*ssm.GetParametersByPathOutput, error) {
	f.calls = append(f.calls, in)
	if f.err != nil {
		return nil, f.err
	}
	i := 0
	if in.NextToken != nil {
		i = int((*in.NextToken)[0] - '0')
	}
	out := &ssm.GetParametersByPathOutput{Parameters: f.pages[i]}
	if i+1 < len(f.pages) {
		tok := string(rune('0' + i + 1))
		out.NextToken = &tok
	}
	return out, nil
}

func param(name, value string, typ ssmtypes.ParameterType) ssmtypes.Parameter {
	return ssmtypes.Parameter{Name: &name, Value: &value, Type: typ}
}

type appCfg struct {
	Database struct {
		URL      string `yaml:"url"`
		MaxConns int    `yaml:"max_conns"`
		Password string
	}
	Hosts  []string
	Stripe struct {
		Key           string
		WebhookSecret string `yaml:"webhook_secret"`
	}
	Retries int
	Banner  string
}

func TestSSMProvider(t *testing.T) {
	fake := &fakeSSM{pages: [][]ssmtypes.Parameter{
		{
			param("/shop/prod/database/url", "postgres://db/shop", ssmtypes.ParameterTypeString),
			param("/shop/prod/database/max-conns", "12", ssmtypes.ParameterTypeString),
		},
		{
			param("/shop/prod/database/password", "pw-123", ssmtypes.ParameterTypeSecureString),
			param("/shop/prod/hosts", "a.test,b.test", ssmtypes.ParameterTypeStringList),
		},
	}}
	p := cfgaws.NewSSMProvider(fake, "/shop/prod/", cfgaws.WithKeyNormalizer(func(s string) string { return strings.ReplaceAll(s, "-", "_") }))
	if p.Name() != "aws-ssm" {
		t.Errorf("name %q", p.Name())
	}
	c, rep, err := config.LoadWithReport[appCfg](config.WithFS(fstest.MapFS{}), config.WithNoDotEnv(), config.WithProviders(p))
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.calls) != 2 || *fake.calls[0].Path != "/shop/prod" || !*fake.calls[0].Recursive || !*fake.calls[0].WithDecryption {
		t.Fatalf("calls %+v", fake.calls)
	}
	if c.Database.URL != "postgres://db/shop" || c.Database.MaxConns != 12 || c.Database.Password != "pw-123" || len(c.Hosts) != 2 {
		t.Fatalf("got %+v", c)
	}
	e, _ := rep.Lookup("database.password")
	if !e.Secret || e.Value != "[REDACTED]" || e.Source != "provider:aws-ssm" {
		t.Errorf("SecureString entry %+v", e)
	}
	if e, _ := rep.Lookup("database.url"); e.Secret {
		t.Errorf("plain String should not be secret: %+v", e)
	}
}

func TestSSMProviderErrors(t *testing.T) {
	p := cfgaws.NewSSMProvider(&fakeSSM{err: errors.New("AccessDenied")}, "/x")
	if _, err := p.Load(context.Background()); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Errorf("got %v", err)
	}
	clash := &fakeSSM{pages: [][]ssmtypes.Parameter{{
		param("/x/a", "1", ssmtypes.ParameterTypeString),
		param("/x/a/b", "2", ssmtypes.ParameterTypeString),
	}}}
	if _, err := cfgaws.NewSSMProvider(clash, "/x").Load(context.Background()); err == nil {
		t.Error("a name that is both a value and a parent should fail")
	}
}

type fakeSM struct {
	secrets map[string]secretsmanager.GetSecretValueOutput
}

func (f *fakeSM) GetSecretValue(_ context.Context, in *secretsmanager.GetSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	out, ok := f.secrets[*in.SecretId]
	if !ok {
		return nil, errors.New("ResourceNotFoundException")
	}
	return &out, nil
}

func str(s string) *string { return &s }

func TestSecretsManagerProvider(t *testing.T) {
	doc, _ := json.Marshal(map[string]any{
		"database": map[string]any{"url": "postgres://sm/db", "max_conns": 1000000},
		"retries":  3,
	})
	fake := &fakeSM{secrets: map[string]secretsmanager.GetSecretValueOutput{
		"shop/prod/app":    {SecretString: str(string(doc))},
		"shop/prod/banner": {SecretString: str("hello")},
		"arn:aws:secretsmanager:us-east-1:1:secret:stripe": {SecretString: str(`{"key":"sk_live","webhook_secret":"whsec"}`)},
		"plain-key": {SecretBinary: []byte("bin")},
	}}
	p := cfgaws.NewSecretsManagerProvider(fake,
		[]string{"shop/prod/app", "shop/prod/banner", "arn:aws:secretsmanager:us-east-1:1:secret:stripe"},
		cfgaws.WithSecretMount("arn:aws:secretsmanager:us-east-1:1:secret:stripe", "stripe"),
	)
	if p.Name() != "aws-secretsmanager" {
		t.Errorf("name %q", p.Name())
	}
	c, rep, err := config.LoadWithReport[appCfg](config.WithFS(fstest.MapFS{}), config.WithNoDotEnv(), config.WithProviders(p))
	if err != nil {
		t.Fatal(err)
	}
	if c.Database.URL != "postgres://sm/db" || c.Database.MaxConns != 1000000 || c.Retries != 3 || c.Banner != "hello" || c.Stripe.Key != "sk_live" || c.Stripe.WebhookSecret != "whsec" {
		t.Fatalf("got %+v", c)
	}
	for _, e := range rep.Entries {
		if e.Source == "provider:aws-secretsmanager" && (!e.Secret || e.Value != "[REDACTED]") {
			t.Errorf("every Secrets Manager value must be secret: %+v", e)
		}
	}
	b, _ := json.Marshal(rep)
	for _, raw := range []string{"postgres://sm/db", "sk_live", "whsec", "hello"} {
		if strings.Contains(string(b), raw) {
			t.Errorf("report leaks %q", raw)
		}
	}

	m, err := cfgaws.NewSecretsManagerProvider(fake, []string{"plain-key"}).Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := m["plain-key"].(config.Secret); !ok || s.Expose() != "bin" {
		t.Errorf("binary secret %#v", m)
	}
	if _, err := cfgaws.NewSecretsManagerProvider(fake, []string{"missing"}).Load(context.Background()); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("missing secret: %v", err)
	}
}
