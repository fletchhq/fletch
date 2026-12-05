package oauth

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Discord returns the preset for Sign in with Discord. The subject is the
// user's snowflake ID; the email is verified only when Discord says so.
func Discord() Preset {
	return Preset{
		Name: "discord",
		Endpoint: Endpoint{
			AuthURL:     "https://discord.com/oauth2/authorize",
			TokenURL:    "https://discord.com/api/oauth2/token",
			UserInfoURL: "https://discord.com/api/users/@me",
		},
		Scopes:  []string{"identify", "email"},
		Profile: discordProfile,
	}
}

func discordProfile(ctx context.Context, client *http.Client, ep Endpoint, tok Token) (Profile, error) {
	var raw map[string]any
	if err := getJSON(ctx, client, ep.UserInfoURL, tok, &raw); err != nil {
		return Profile{}, err
	}
	id := str(raw, "id")
	p := Profile{Subject: id, Email: str(raw, "email"), Name: str(raw, "global_name"), Raw: raw}
	p.EmailVerified = p.Email != "" && boolean(raw, "verified")
	if p.Name == "" {
		p.Name = str(raw, "username")
	}
	if av := str(raw, "avatar"); av != "" && id != "" {
		p.Picture = "https://cdn.discordapp.com/avatars/" + url.PathEscape(id) + "/" + url.PathEscape(av) + ".png"
	}
	return p, nil
}

// Microsoft returns the preset for Microsoft identity platform sign-in. The
// tenant is "common" when empty, or "organizations", "consumers", a tenant
// ID or a verified domain; it is path-escaped. The profile comes from
// Microsoft Graph /v1.0/me. The subject is the Graph object ID. Microsoft
// does not verify the mail attribute, so EmailVerified is always false.
func Microsoft(tenant string) Preset {
	if tenant == "" {
		tenant = "common"
	}
	base := "https://login.microsoftonline.com/" + url.PathEscape(tenant) + "/oauth2/v2.0"
	return Preset{
		Name: "microsoft",
		Endpoint: Endpoint{
			AuthURL:     base + "/authorize",
			TokenURL:    base + "/token",
			UserInfoURL: "https://graph.microsoft.com/v1.0/me",
		},
		Scopes:  []string{"openid", "profile", "email", "offline_access", "User.Read"},
		Profile: microsoftProfile,
	}
}

func microsoftProfile(ctx context.Context, client *http.Client, ep Endpoint, tok Token) (Profile, error) {
	var raw map[string]any
	if err := getJSON(ctx, client, ep.UserInfoURL, tok, &raw); err != nil {
		return Profile{}, err
	}
	email := str(raw, "mail")
	if email == "" {
		if upn := str(raw, "userPrincipalName"); strings.Contains(upn, "@") {
			email = upn
		}
	}
	return Profile{Subject: str(raw, "id"), Email: email, Name: str(raw, "displayName"), Raw: raw}, nil
}

// Slack returns the preset for Sign in with Slack (OpenID Connect).
func Slack() Preset {
	return Preset{
		Name: "slack",
		Endpoint: Endpoint{
			AuthURL:     "https://slack.com/openid/connect/authorize",
			TokenURL:    "https://slack.com/api/openid.connect.token",
			UserInfoURL: "https://slack.com/api/openid.connect.userInfo",
		},
		Scopes:  []string{"openid", "profile", "email"},
		Profile: slackProfile,
	}
}

func slackProfile(ctx context.Context, client *http.Client, ep Endpoint, tok Token) (Profile, error) {
	var raw map[string]any
	if err := getJSON(ctx, client, ep.UserInfoURL, tok, &raw); err != nil {
		return Profile{}, err
	}
	if ok, _ := raw["ok"].(bool); !ok {
		return Profile{}, fmt.Errorf("%w: slack error %q", ErrProfile, str(raw, "error"))
	}
	return Profile{Subject: str(raw, "sub"), Email: str(raw, "email"), EmailVerified: boolean(raw, "email_verified"), Name: str(raw, "name"), Picture: str(raw, "picture"), Raw: raw}, nil
}

// X returns the preset for Sign in with X (Twitter) using OAuth 2.0 with
// PKCE. X confidential clients authenticate to the token endpoint with HTTP
// Basic. X does not return an email with these scopes.
func X() Preset {
	return Preset{
		Name: "x",
		Endpoint: Endpoint{
			AuthURL:     "https://x.com/i/oauth2/authorize",
			TokenURL:    "https://api.x.com/2/oauth2/token",
			UserInfoURL: "https://api.x.com/2/users/me?user.fields=profile_image_url",
			BasicAuth:   true,
		},
		Scopes:  []string{"users.read", "tweet.read", "offline.access"},
		Profile: xProfile,
	}
}

// Twitter is X under its former name.
func Twitter() Preset { return X() }

func xProfile(ctx context.Context, client *http.Client, ep Endpoint, tok Token) (Profile, error) {
	var raw struct {
		Data map[string]any `json:"data"`
	}
	if err := getJSON(ctx, client, ep.UserInfoURL, tok, &raw); err != nil {
		return Profile{}, err
	}
	d := raw.Data
	name := str(d, "name")
	if name == "" {
		name = str(d, "username")
	}
	return Profile{Subject: str(d, "id"), Name: name, Picture: str(d, "profile_image_url"), Raw: d}, nil
}

// LinkedIn returns the preset for Sign in with LinkedIn (OpenID Connect).
func LinkedIn() Preset {
	return Preset{
		Name: "linkedin",
		Endpoint: Endpoint{
			AuthURL:     "https://www.linkedin.com/oauth/v2/authorization",
			TokenURL:    "https://www.linkedin.com/oauth/v2/accessToken",
			UserInfoURL: "https://api.linkedin.com/v2/userinfo",
		},
		Scopes:  []string{"openid", "profile", "email"},
		Profile: oidcProfile,
	}
}

// GitLab returns the preset for GitLab. baseURL is the instance root, such as
// "https://gitlab.example.com"; empty means https://gitlab.com. New checks
// that it is https (or loopback http).
func GitLab(baseURL string) Preset {
	if baseURL == "" {
		baseURL = "https://gitlab.com"
	}
	base := strings.TrimRight(baseURL, "/")
	return Preset{
		Name: "gitlab",
		Endpoint: Endpoint{
			AuthURL:     base + "/oauth/authorize",
			TokenURL:    base + "/oauth/token",
			UserInfoURL: base + "/oauth/userinfo",
		},
		Scopes:  []string{"openid", "email", "profile"},
		Profile: oidcProfile,
	}
}

// Facebook returns the preset for Facebook Login. Facebook does not verify
// email addresses for this purpose, so EmailVerified is always false.
func Facebook() Preset {
	return Preset{
		Name: "facebook",
		Endpoint: Endpoint{
			AuthURL:     "https://www.facebook.com/v21.0/dialog/oauth",
			TokenURL:    "https://graph.facebook.com/v21.0/oauth/access_token",
			UserInfoURL: "https://graph.facebook.com/v21.0/me?fields=id,name,email,picture",
		},
		Scopes:  []string{"public_profile", "email"},
		Profile: facebookProfile,
	}
}

func facebookProfile(ctx context.Context, client *http.Client, ep Endpoint, tok Token) (Profile, error) {
	var raw map[string]any
	if err := getJSON(ctx, client, ep.UserInfoURL, tok, &raw); err != nil {
		return Profile{}, err
	}
	p := Profile{Subject: str(raw, "id"), Email: str(raw, "email"), Name: str(raw, "name"), Raw: raw}
	if pic, ok := raw["picture"].(map[string]any); ok {
		if d, ok := pic["data"].(map[string]any); ok {
			p.Picture = str(d, "url")
		}
	}
	return p, nil
}
