package resend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"

	"fletch.page/mail"
)

var _ mail.DomainManager = (*Mailer)(nil)

// DomainsEndpoint sets the full domain collection URL. By default it is
// the /domains sibling of an /emails endpoint. Other send paths require
// an explicit URL. Use a separate Mailer for management credentials.
func DomainsEndpoint(u string) Option { return func(m *Mailer) { m.domainsEndpoint = &u } }

func (m *Mailer) domainURL() (string, error) {
	raw := m.endpoint
	if m.domainsEndpoint != nil {
		raw = *m.domainsEndpoint
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#%\\") || u.EscapedPath() != u.Path {
		return "", errors.New("resend: invalid domain endpoint")
	}
	if m.domainsEndpoint == nil {
		if !strings.HasSuffix(u.Path, "/emails") {
			return "", errors.New("resend: configure DomainsEndpoint for custom send URL")
		}
		u.Path = strings.TrimSuffix(u.Path, "/emails") + "/domains"
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if u.Path != "" && path.Clean(u.Path) != u.Path {
		return "", errors.New("resend: unsafe domain endpoint path")
	}
	return u.String(), nil
}

func validDomain(name string) bool {
	if len(name) > 253 || !strings.Contains(name, ".") {
		return false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func validDomainID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/\\%?#") && visibleASCII(id)
}

// CreateDomain registers an ASCII DNS name and returns the provider's DNS instructions.
func (m *Mailer) CreateDomain(ctx context.Context, name string) (mail.SendingDomain, error) {
	if !validDomain(name) {
		return mail.SendingDomain{}, errors.New("resend: invalid domain name")
	}
	return m.domain(ctx, http.MethodPost, "", name)
}

// GetDomain fetches the current status and DNS records by provider ID.
func (m *Mailer) GetDomain(ctx context.Context, id string) (mail.SendingDomain, error) {
	return m.domain(ctx, http.MethodGet, id, "")
}

// VerifyDomain requests verification by ID. Success does not mean verified.
func (m *Mailer) VerifyDomain(ctx context.Context, id string) error {
	_, err := m.domain(ctx, http.MethodPost, id, "")
	return err
}

// DeleteDomain removes the given provider ID. Authorize it before calling.
func (m *Mailer) DeleteDomain(ctx context.Context, id string) error {
	_, err := m.domain(ctx, http.MethodDelete, id, "")
	return err
}

func (m *Mailer) domain(ctx context.Context, method, id, name string) (mail.SendingDomain, error) {
	var zero mail.SendingDomain
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if m.apiKey == "" {
		return zero, errNoKey
	}
	endpoint, err := m.domainURL()
	if err != nil {
		return zero, err
	}
	var body []byte
	if name != "" {
		body, err = json.Marshal(map[string]string{"name": name})
		if err != nil {
			return zero, err
		}
	} else {
		if !validDomainID(id) {
			return zero, errors.New("resend: invalid domain ID")
		}
		endpoint += "/" + url.PathEscape(id)
		if method == http.MethodPost {
			endpoint += "/verify"
		}
	}
	req, err := m.request(ctx, method, endpoint, body)
	if err != nil {
		return zero, errors.New("resend: invalid domain request")
	}
	var result struct {
		mail.SendingDomain
		Object  string
		Deleted bool
	}
	if err := m.doJSON(req, &result); err != nil {
		return zero, err
	}
	if !validDomainID(result.ID) || id != "" && result.ID != id || result.Object != "" && result.Object != "domain" {
		return zero, errors.New("resend: invalid domain acknowledgement")
	}
	if result.Name != "" && (!validDomain(result.Name) || name != "" && !strings.EqualFold(result.Name, name)) {
		return zero, errors.New("resend: invalid domain response name")
	}
	if result.Deleted != (method == http.MethodDelete) {
		return zero, errors.New("resend: unexpected domain deletion status")
	}
	return result.SendingDomain, nil
}
