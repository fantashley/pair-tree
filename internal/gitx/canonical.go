package gitx

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Forges are the hosts where every transport names the same repository
// and the SSH login is always git, so their URLs canonicalize to
// https://HOST/PATH. See docs/DESIGN.md, "One repository, many
// spellings".
var forges = map[string]bool{
	"github.com":    true,
	"gitlab.com":    true,
	"bitbucket.org": true,
	"codeberg.org":  true,
}

// sshForges are SSH endpoints of forges on another host and port.
var sshForges = map[string]string{
	"ssh.github.com:443": "github.com",
}

// remoteHelper matches a remote helper's transport::address.
var remoteHelper = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+.-]*::`)

// IsRemoteHelper reports whether a remote URL is Git's
// TRANSPORT::ADDRESS, which runs a remote helper.
func IsRemoteHelper(raw string) bool { return remoteHelper.MatchString(raw) }

var defaultPorts = map[string]string{"ssh": "22", "git": "9418", "http": "80", "https": "443"}

// RemoteURL is a remote URL taken apart, as CanonicalRemote reads it.
type RemoteURL struct {
	Scheme string // ssh, git, http or https; "ssh" for scp-style
	User   string // an SSH login; "" if none
	Host   string // lowercased; an IPv6 address without brackets
	Port   string // "" for none, or git's, HTTP's or HTTPS's default; an SSH port as written
	Path   string // as written; scp-style relative paths have no leading "/"
	// SCP is set for an scp-style address (user@host:path).
	SCP bool
	// Resolved is set by ResolveSSH: Port is the one SSH uses, so 22 on
	// a forge is the forge. An unresolved URL that writes a port isn't
	// known to reach the same place as the portless one.
	Resolved bool
	// Escaped is set when Path is a URL's path as written, escapes and
	// all (git, http and https: a server may tell %2F from "/", so it is
	// never decoded); an ssh:// URL's path is decoded, as Git sends it,
	// and an scp-style path is literal.
	Escaped bool
}

// ParseRemoteURL takes a network remote URL apart: an ssh://, git+ssh://,
// ssh+git://, git://, http:// or https:// URL without a query or
// fragment, or an scp-style address. It returns false for anything else
// (a local path, file:, a remote helper).
func ParseRemoteURL(raw string) (RemoteURL, bool) {
	if raw == "" || remoteHelper.MatchString(raw) || strings.ContainsAny(raw, "\x00\n\r\t ") {
		return RemoteURL{}, false
	}
	if i := strings.Index(raw, "://"); i >= 0 {
		scheme := strings.ToLower(raw[:i])
		switch scheme {
		case "git+ssh", "ssh+git":
			scheme = "ssh"
		case "ssh", "git", "http", "https":
		default:
			return RemoteURL{}, false
		}
		u, err := url.Parse(raw)
		// (A bare "#" leaves Fragment empty: it is refused as a bare "?".)
		if err != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || strings.Contains(raw, "#") || u.Opaque != "" || u.Host == "" {
			return RemoteURL{}, false
		}
		// The path as written: everything from the first "/" after the
		// authority (which holds no "/"), never decoded.
		path := ""
		if j := strings.IndexByte(raw[i+3:], '/'); j >= 0 {
			path = raw[i+3+j:]
		}
		r := RemoteURL{Scheme: scheme, Host: strings.ToLower(u.Hostname()), Port: u.Port(), Path: path, Escaped: true}
		if scheme == "ssh" {
			// Git decodes an SSH URL's path before handing it to the
			// server: compare the path it sends.
			r.Path, r.Escaped = u.Path, false
		}
		if r.Host == "" {
			return RemoteURL{}, false
		}
		if r.Port != "" {
			if _, err := strconv.Atoi(r.Port); err != nil {
				return RemoteURL{}, false
			}
			// An SSH port is kept as written, 22 included: without
			// one, the SSH configuration may choose another.
			if scheme != "ssh" && r.Port == defaultPorts[scheme] {
				r.Port = ""
			}
		}
		if scheme == "ssh" && u.User != nil {
			r.User = u.User.Username()
		}
		if !r.safe() {
			return RemoteURL{}, false
		}
		return r, true
	}
	if IsLocalPath(raw) {
		return RemoteURL{}, false
	}
	// scp-style: [user@]host:path, no "/" before the first ":"; the host
	// may be bracketed ([::1]:path).
	rest := raw
	var r RemoteURL
	r.Scheme, r.SCP = "ssh", true
	if at, colon := strings.IndexByte(rest, '@'), strings.IndexByte(rest, ':'); at >= 0 && at < colon {
		r.User, rest = rest[:at], rest[at+1:]
	}
	var host string
	if strings.HasPrefix(rest, "[") {
		end := strings.IndexByte(rest, ']')
		if end < 0 || end+1 >= len(rest) || rest[end+1] != ':' {
			return RemoteURL{}, false
		}
		host, rest = rest[1:end], rest[end+2:]
	} else {
		c := strings.IndexByte(rest, ':')
		if c < 0 {
			return RemoteURL{}, false
		}
		host, rest = rest[:c], rest[c+1:]
	}
	if host == "" || rest == "" || strings.ContainsAny(host, "/@[]") {
		return RemoteURL{}, false
	}
	if net.ParseIP(host) == nil && strings.Contains(host, ":") {
		return RemoteURL{}, false
	}
	r.Host, r.Path = strings.ToLower(host), rest
	if !r.safe() {
		return RemoteURL{}, false
	}
	return r, true
}

// safe reports whether u's host and login can't be read as options.
func (u RemoteURL) safe() bool {
	return !strings.HasPrefix(u.Host, "-") && !strings.HasPrefix(u.User, "-")
}

// String writes u back as a URL: scp-style if it is one and its path is
// relative, else scheme://[user@]host[:port]/path.
func (u RemoteURL) String() string {
	host := u.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if u.SCP && !strings.HasPrefix(u.Path, "/") {
		if u.User != "" {
			return u.User + "@" + host + ":" + u.Path
		}
		return host + ":" + u.Path
	}
	var b strings.Builder
	b.WriteString(u.Scheme + "://")
	if u.User != "" {
		b.WriteString(url.User(u.User).String() + "@")
	}
	b.WriteString(host)
	if u.Port != "" {
		b.WriteString(":" + u.Port)
	}
	b.WriteString(u.escapedPath(u.Path))
	return b.String()
}

// forge returns the forge u names, if it does: a forge host on the
// scheme's default port (or a forge's SSH endpoint), over SSH with the
// login git or none.
func (u RemoteURL) forge() (string, bool) {
	if u.Scheme == "ssh" && u.User != "" && u.User != "git" {
		return "", false
	}
	if forges[u.Host] && (u.Port == "" || u.Resolved && u.Scheme == "ssh" && u.Port == "22") {
		return u.Host, true
	}
	if u.Scheme == "ssh" {
		if f, ok := sshForges[u.Host+":"+u.Port]; ok {
			return f, true
		}
	}
	return "", false
}

// Canonical returns u's canonical form (see CanonicalRemote), or false.
func (u RemoteURL) Canonical() (string, bool) {
	if f, ok := u.forge(); ok {
		p := strings.TrimLeft(u.Path, "/")
		p = strings.TrimRight(p, "/")
		p = strings.TrimSuffix(p, ".git")
		p = strings.TrimRight(p, "/")
		if p == "" {
			return "", false
		}
		return "https://" + f + u.escapedPath(p), true
	}
	if u.SCP && !strings.HasPrefix(u.Path, "/") {
		// Relative to a login's home folder, which another login
		// doesn't share: no portable form.
		return "", false
	}
	if u.Scheme != "ssh" {
		u.User = ""
	}
	u.SCP = false
	return u.String(), true
}

// CanonicalRemote returns the canonical form of a remote URL, by which
// two spellings of one repository are compared: on a known forge
// (github.com, gitlab.com, bitbucket.org, codeberg.org; GitHub's SSH
// endpoint ssh.github.com:443), https://HOST/PATH with a leading "/",
// trailing "/"s and one ".git" dropped; elsewhere the URL with its host
// lowercased, the default port of git, http and https dropped (an SSH
// port is kept as written), git+ssh and ssh+git written ssh, an HTTP
// URL's userinfo dropped and an absolute scp-style path written as an
// ssh:// URL, its path and SSH login kept as they are. It returns false for a local path, a file: URL, a remote helper, a
// URL with a query or fragment, and a relative scp-style path off a
// forge. See docs/DESIGN.md, "One repository, many spellings".
func CanonicalRemote(raw string) (string, bool) {
	u, ok := ParseRemoteURL(raw)
	if !ok {
		return "", false
	}
	return u.Canonical()
}

// SSHTimeout bounds ResolveSSH.
const SSHTimeout = 5 * time.Second

// ResolveSSH returns u, an SSH URL, with the host, port and login that
// OpenSSH's configuration gives it (ssh -G, with u's login and port, as
// git fetch would connect): an alias such as github-personal becomes the
// host it stands for. It never connects, but the configuration can run
// commands (Match exec), so it is only run when the person asks (pair-tree
// project endpoint --ssh).
func ResolveSSH(ctx context.Context, u RemoteURL) (RemoteURL, error) {
	if u.Scheme != "ssh" || !u.safe() {
		return RemoteURL{}, fmt.Errorf("%s isn't an SSH URL", u)
	}
	ctx, cancel := context.WithTimeout(ctx, SSHTimeout)
	defer cancel()
	args := []string{"-G"}
	if u.User != "" {
		args = append(args, "-l", u.User)
	}
	if u.Port != "" {
		args = append(args, "-p", u.Port)
	}
	args = append(args, "--", u.Host)
	cmd := exec.CommandContext(ctx, "ssh", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return RemoteURL{}, fmt.Errorf("ssh -G %s: no answer within %v", u.Host, SSHTimeout)
		}
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg != "" {
			return RemoteURL{}, fmt.Errorf("ssh -G %s: %v: %s", u.Host, err, msg)
		}
		return RemoteURL{}, fmt.Errorf("ssh -G %s: %w", u.Host, err)
	}
	r := u
	var host string
	for _, line := range strings.Split(string(out), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		switch strings.ToLower(k) {
		case "hostname":
			host = strings.ToLower(strings.TrimSpace(v))
		case "port":
			r.Port = strings.TrimSpace(v)
		case "user":
			r.User = strings.TrimSpace(v)
		}
	}
	if host == "" {
		return RemoteURL{}, fmt.Errorf("ssh -G %s gave no hostname", u.Host)
	}
	if _, err := strconv.Atoi(r.Port); err != nil {
		return RemoteURL{}, fmt.Errorf("ssh -G %s gave no port", u.Host)
	}
	r.Host, r.Resolved = host, true
	if !r.safe() || strings.ContainsAny(r.Host, "/@[] ") {
		return RemoteURL{}, fmt.Errorf("ssh -G %s gave an unusable host %q", u.Host, host)
	}
	return r, nil
}

// escapedPath writes a path of u's as a URL path with a leading "/": as
// it is if u's path is a URL's (Escaped), else escaped.
func (u RemoteURL) escapedPath(p string) string {
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if u.Escaped {
		return p
	}
	return (&url.URL{Path: p}).EscapedPath()
}

// RepositoryName returns the name a remote URL's repository is shown
// by, from its canonical form: on a forge its whole path (OWNER/REPO,
// or a group path), elsewhere the path's last two segments, in both
// cases without a final ".git"; short is the last segment alone. It
// returns false for a URL without a canonical form, or whose path names
// nothing.
func RepositoryName(raw string) (name, short string, ok bool) {
	u, ok := ParseRemoteURL(raw)
	if !ok {
		return "", "", false
	}
	if _, ok := u.Canonical(); !ok {
		return "", "", false
	}
	p := strings.Trim(u.Path, "/")
	p = strings.TrimRight(strings.TrimSuffix(p, ".git"), "/")
	var segs []string
	for _, s := range strings.Split(p, "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	if len(segs) == 0 {
		return "", "", false
	}
	if _, forge := u.forge(); !forge && len(segs) > 2 {
		segs = segs[len(segs)-2:]
	}
	return strings.Join(segs, "/"), segs[len(segs)-1], true
}
