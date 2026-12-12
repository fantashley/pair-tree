package remote

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// A GCS remote can name the endpoint it is reached through and a
// project billed for its requests. See docs/DESIGN.md, "GCS backend",
// Endpoint and billing project.

// ErrEndpoint is wrapped by every error about a GCS endpoint.
var ErrEndpoint = errors.New("GCS endpoint")

// ErrEndpointNotAllowed is wrapped by the error for an endpoint that
// isn't Google's and that the person didn't allow to receive tokens.
var ErrEndpointNotAllowed = errors.New("isn't one of Google's Cloud Storage endpoints, and this remote's OAuth tokens may be sent there only if you allow it (--allow-token-to-endpoint)")

// dnsLabel is one DNS label as an endpoint's host may have it.
const dnsLabel = `[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?`

var (
	hostLabel      = regexp.MustCompile(`^` + dnsLabel + `$`)
	regionalHost   = regexp.MustCompile(`^storage\.` + dnsLabel + `\.rep\.googleapis\.com$`)
	pscHost        = regexp.MustCompile(`^storage-` + dnsLabel + `\.p\.googleapis\.com$`)
	userProjectID  = regexp.MustCompile(`^([a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?:)?[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	googleNamedEnd = []string{"storage.googleapis.com", "www.googleapis.com"}
)

// endpointError never quotes the endpoint as given: it may hold a
// password or a signed query.
func endpointError(raw, why string) error {
	return fmt.Errorf("%w %s", ErrEndpoint, why)
}

// CanonicalGCSEndpoint checks an endpoint as given to --endpoint and
// returns its canonical form: "https://HOST" or "https://HOST:PORT",
// host lowercased without a trailing dot, port 443 dropped. The default
// endpoint, and "", are "".
func CanonicalGCSEndpoint(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", endpointError(raw, "isn't a URL")
	}
	switch {
	case u.Scheme != "https":
		return "", endpointError(raw, "must be an https:// URL")
	case u.Opaque != "" || u.Host == "":
		return "", endpointError(raw, "has no host")
	case u.User != nil:
		return "", endpointError(raw, "has user information")
	case u.RawQuery != "" || u.ForceQuery:
		return "", endpointError(raw, "has a query")
	case u.Fragment != "" || u.RawFragment != "" || strings.Contains(raw, "#"):
		return "", endpointError(raw, "has a fragment")
	case u.Path != "" && u.Path != "/":
		return "", endpointError(raw, "has a path: give only https://HOST[:PORT]")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "", endpointError(raw, "has no host")
	}
	if ip := net.ParseIP(host); ip == nil {
		for _, l := range strings.Split(host, ".") {
			if !hostLabel.MatchString(l) {
				return "", endpointError(raw, "has a host that isn't a DNS name or an IP address")
			}
		}
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 || p != strconv.Itoa(n) {
			return "", endpointError(raw, "has a bad port")
		}
		if n != 443 {
			host += ":" + p
		}
	}
	out := "https://" + host
	if out == GCSEndpoint {
		return "", nil
	}
	return out, nil
}

// IsGoogleEndpoint reports whether a canonical endpoint is one of
// Google's: the default (""), storage.googleapis.com,
// www.googleapis.com, a regional endpoint
// (storage.LOCATION.rep.googleapis.com) or a Private Service Connect
// endpoint (storage-NAME.p.googleapis.com), on port 443.
func IsGoogleEndpoint(canonical string) bool {
	if canonical == "" {
		return true
	}
	host, ok := strings.CutPrefix(canonical, "https://")
	if !ok || strings.Contains(host, ":") {
		return false
	}
	for _, h := range googleNamedEnd {
		if host == h {
			return true
		}
	}
	return regionalHost.MatchString(host) || pscHost.MatchString(host)
}

// CheckGCSEndpoint checks a GCS remote's endpoint and token consent as
// OpenGCS does: it returns the canonical endpoint ("" for the default),
// or an error for one that is malformed, or that isn't Google's and
// isn't exactly the consented origin.
func CheckGCSEndpoint(endpoint, consent string) (string, error) {
	ep, err := CanonicalGCSEndpoint(endpoint)
	if err != nil {
		return "", err
	}
	if !IsGoogleEndpoint(ep) && (consent == "" || consent != ep) {
		return "", fmt.Errorf("%w %s %w", ErrEndpoint, ep, ErrEndpointNotAllowed)
	}
	return ep, nil
}

// CheckUserProject returns an error unless id is a valid project ID
// (optionally domain-scoped, DOMAIN:ID) to bill a remote's requests to.
func CheckUserProject(id string) error {
	if !userProjectID.MatchString(id) {
		return fmt.Errorf("invalid user project %q: a project ID is 6 to 30 lowercase letters, digits and '-', starting with a letter and not ending with '-'", id)
	}
	return nil
}

// sameOrigin reports whether u is on the origin of base: the same
// scheme, host (case and a trailing dot aside) and port (the scheme's
// default when none is written).
func sameOrigin(u, base *url.URL) bool {
	if u == nil || base == nil || !strings.EqualFold(u.Scheme, base.Scheme) {
		return false
	}
	host := func(v *url.URL) string { return strings.TrimSuffix(strings.ToLower(v.Hostname()), ".") }
	port := func(v *url.URL) string {
		if p := v.Port(); p != "" {
			return p
		}
		switch strings.ToLower(v.Scheme) {
		case "https":
			return "443"
		case "http":
			return "80"
		}
		return ""
	}
	return host(u) != "" && host(u) == host(base) && port(u) == port(base)
}
