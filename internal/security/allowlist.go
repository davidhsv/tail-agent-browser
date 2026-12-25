package security

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

var (
	// ErrInvalidURL indicates a malformed, empty, relative, or hostless URL.
	ErrInvalidURL = errors.New("invalid URL")
	// ErrSchemeNotAllowed indicates a URL scheme other than http or https.
	ErrSchemeNotAllowed = errors.New("URL scheme not allowed")
	// ErrDomainNotAllowed indicates a URL host not permitted by the configured allowlist.
	ErrDomainNotAllowed = errors.New("domain not allowed")
)

type domainPattern struct {
	raw      string
	wildcard bool
	host     string // exact host (without trailing dot) when wildcard == false
	suffix   string // ".example.com" when wildcard == true
}

// Allowlist validates target URLs against scheme restrictions and optional domain patterns.
type Allowlist struct {
	domains  []string
	patterns []domainPattern
}

// NewAllowlist builds a URL allowlist from exact hostnames (e.g. "example.com")
// and wildcard subdomain patterns (e.g. "*.example.com").
// An empty domain list permits any valid http or https host.
func NewAllowlist(domains []string) (*Allowlist, error) {
	al := &Allowlist{}
	if len(domains) == 0 {
		return al, nil
	}

	al.domains = make([]string, 0, len(domains))
	al.patterns = make([]domainPattern, 0, len(domains))

	for _, raw := range domains {
		p, err := parseDomainPattern(raw)
		if err != nil {
			return nil, err
		}
		al.domains = append(al.domains, p.raw)
		al.patterns = append(al.patterns, p)
	}

	return al, nil
}

// Domains returns a copy of the normalized allowed domain patterns.
func (a *Allowlist) Domains() []string {
	if a == nil || len(a.domains) == 0 {
		return nil
	}
	out := make([]string, len(a.domains))
	copy(out, a.domains)
	return out
}

// CheckURL validates that rawURL is an absolute http or https URL with a non-empty host
// and, if domain restrictions are configured, matches at least one allowed pattern.
func (a *Allowlist) CheckURL(rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return fmt.Errorf("%w: empty URL", ErrInvalidURL)
	}
	if trimmed != rawURL {
		return fmt.Errorf("%w: URL must not have leading or trailing whitespace", ErrInvalidURL)
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}

	if u.Scheme == "" {
		return fmt.Errorf("%w: missing scheme", ErrInvalidURL)
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: %s (only http and https are allowed)", ErrSchemeNotAllowed, scheme)
	}

	host := strings.ToLower(u.Hostname())
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return fmt.Errorf("%w: missing host", ErrInvalidURL)
	}

	if a == nil || len(a.patterns) == 0 {
		return nil
	}

	for _, p := range a.patterns {
		if p.matches(host) {
			return nil
		}
	}

	return fmt.Errorf("%w: %s", ErrDomainNotAllowed, host)
}

func (p domainPattern) matches(host string) bool {
	if p.wildcard {
		// "*.example.com" matches "sub.example.com" and "a.b.example.com",
		// but NOT "example.com" or "evil-example.com".
		return len(host) > len(p.suffix) && strings.HasSuffix(host, p.suffix)
	}
	return host == p.host
}

func parseDomainPattern(raw string) (domainPattern, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "" {
		return domainPattern{}, errors.New("invalid allowlist pattern: empty domain")
	}
	if strings.ContainsAny(norm, " \t\r\n") {
		return domainPattern{}, fmt.Errorf("invalid allowlist pattern %q: must not contain whitespace", raw)
	}
	if strings.Contains(norm, "://") || strings.ContainsAny(norm, "/?#@") {
		return domainPattern{}, fmt.Errorf("invalid allowlist pattern %q: specify hostnames only without scheme, path, query, or userinfo", raw)
	}
	if strings.Contains(norm, ":") {
		return domainPattern{}, fmt.Errorf("invalid allowlist pattern %q: specify hostnames without port", raw)
	}

	if strings.HasPrefix(norm, "*.") {
		base := strings.TrimSuffix(norm[2:], ".")
		if base == "" || strings.HasPrefix(base, ".") || strings.Contains(base, "*") || strings.Contains(base, "..") {
			return domainPattern{}, fmt.Errorf("invalid wildcard allowlist pattern %q", raw)
		}
		return domainPattern{
			raw:      "*." + base,
			wildcard: true,
			suffix:   "." + base,
		}, nil
	}

	if strings.Contains(norm, "*") {
		return domainPattern{}, fmt.Errorf("invalid allowlist pattern %q: wildcard is only allowed as a leading '*.' prefix", raw)
	}

	host := strings.TrimSuffix(norm, ".")
	if host == "" || strings.HasPrefix(host, ".") || strings.Contains(host, "..") {
		return domainPattern{}, fmt.Errorf("invalid allowlist pattern %q", raw)
	}

	return domainPattern{
		raw:  host,
		host: host,
	}, nil
}
