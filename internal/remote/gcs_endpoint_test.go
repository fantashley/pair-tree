package remote_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/remote/gcsfake"
	"github.com/fantashley/pair-tree/internal/remote/remotetest"
)

// tlsFake opens o on the TLS fake s as an origin of its own (not
// Google's), which o allows to receive tokens, through a transport that
// trusts the fake's certificate.
func tlsFake(s *gcsfake.Server, o remote.GCSOptions) remote.GCSOptions {
	o.Endpoint = s.URL
	o.TokenEndpointConsent = s.URL
	remote.SetGCSBase(&o, s.Client().Transport)
	return o
}

// asGoogle is a transport that reaches the TLS fake s whatever host a
// request names, checking the fake's certificate (example.com's).
func asGoogle(s *gcsfake.Server) http.RoundTripper {
	t := s.Client().Transport.(*http.Transport).Clone()
	addr := s.Listener.Addr().String()
	t.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	t.TLSClientConfig = t.TLSClientConfig.Clone()
	t.TLSClientConfig.ServerName = "example.com"
	return t
}

func TestGCSEndpointCanonical(t *testing.T) {
	for _, c := range []struct {
		in, out string
		google  bool
		bad     string
	}{
		{"", "", true, ""},
		{"https://storage.googleapis.com", "", true, ""},
		{"HTTPS://Storage.GoogleAPIs.com.:443/", "", true, ""},
		{"https://www.googleapis.com", "https://www.googleapis.com", true, ""},
		{"https://storage.us-east1.rep.googleapis.com", "https://storage.us-east1.rep.googleapis.com", true, ""},
		{"https://storage-pairtree1.p.googleapis.com/", "https://storage-pairtree1.p.googleapis.com", true, ""},
		{"https://storage.private.googleapis.com", "https://storage.private.googleapis.com", false, ""},
		{"https://storage.a.b.rep.googleapis.com", "https://storage.a.b.rep.googleapis.com", false, ""},
		{"https://storage-x.p.googleapis.com.evil.example", "https://storage-x.p.googleapis.com.evil.example", false, ""},
		{"https://xstorage.googleapis.com", "https://xstorage.googleapis.com", false, ""},
		{"https://storage.googleapis.com:8443", "https://storage.googleapis.com:8443", false, ""},
		{"https://10.0.0.5", "https://10.0.0.5", false, ""},
		{"https://[::1]:8443", "https://[::1]:8443", false, ""},
		{"https://gcs.corp.example:443", "https://gcs.corp.example", false, ""},
		{"http://storage.googleapis.com", "", false, "https://"},
		{"storage.googleapis.com", "", false, "https://"},
		{"https://user@storage.googleapis.com", "", false, "user information"},
		{"https://storage.googleapis.com/storage/v1", "", false, "a path"},
		{"https://storage.googleapis.com?x=1", "", false, "a query"},
		{"https://storage.googleapis.com?", "", false, "a query"},
		{"https://storage.googleapis.com#f", "", false, "a fragment"},
		{"https://storage.googleapis.com#", "", false, "a fragment"},
		{"https://bad_host.example", "", false, "DNS name"},
		{"https://storage.googleapis.com:0", "", false, "port"},
		{"https://storage.googleapis.com:99999", "", false, "port"},
		{"https://:443", "", false, "no host"},
	} {
		got, err := remote.CanonicalGCSEndpoint(c.in)
		if c.bad != "" {
			if !errors.Is(err, remote.ErrEndpoint) || !strings.Contains(err.Error(), c.bad) {
				t.Errorf("%q: %q, %v; want an error about %s", c.in, got, err, c.bad)
			}
			continue
		}
		if err != nil || got != c.out {
			t.Errorf("%q: %q, %v; want %q", c.in, got, err, c.out)
			continue
		}
		if g := remote.IsGoogleEndpoint(got); g != c.google {
			t.Errorf("%q: Google %v", c.in, g)
		}
		// Consent is for the exact origin.
		ep, err := remote.CheckGCSEndpoint(c.in, "")
		if c.google != (err == nil) || err == nil && ep != c.out {
			t.Errorf("%q without consent: %q, %v", c.in, ep, err)
		}
		if !c.google {
			if !errors.Is(err, remote.ErrEndpointNotAllowed) {
				t.Errorf("%q without consent: %v", c.in, err)
			}
			if ep, err := remote.CheckGCSEndpoint(c.in, c.out); err != nil || ep != c.out {
				t.Errorf("%q with consent: %q, %v", c.in, ep, err)
			}
			if _, err := remote.CheckGCSEndpoint(c.in, c.out+"1"); !errors.Is(err, remote.ErrEndpointNotAllowed) {
				t.Errorf("%q with another origin's consent: %v", c.in, err)
			}
		}
	}
	for _, p := range []string{"my-project", "abcdef", "a23456789012345678901234567890", "example.com:my-project"} {
		if err := remote.CheckUserProject(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"", "abcde", "a234567890123456789012345678901", "1project", "My-Project", "project-", "my_project", "my project", ":my-project", "a/b-project"} {
		if err := remote.CheckUserProject(p); err == nil {
			t.Errorf("%q accepted", p)
		}
	}
}

// A regional endpoint, by its Google name, with a user project, on a
// requester-pays bucket: every call works through the real token path,
// every request goes to that origin with the token, media through
// /download, and userProject on every request but a session's chunks.
func TestGCSRegionalEndpoint(t *testing.T) {
	ts := newTokenServer(t)
	creds := writeCreds(t, userCreds(ts.URL+"/token"), 0o600)
	const host = "storage.us-east1.rep.googleapis.com"
	var servers []*gcsfake.Server
	remotetest.Run(t, func(t *testing.T) remote.Remote {
		s := gcsfake.NewTLS(t)
		s.Token = "tok-user"
		s.PageSize = 2
		s.RefusePlainMedia = true
		s.RequesterPays(testBucket, "billed-project")
		servers = append(servers, s)
		o := remote.GCSOptions{Bucket: testBucket, Prefix: "team", Endpoint: "https://" + host + "/", UserProject: "billed-project",
			CredentialsFile: creds, Retry: fastRetry, Resumable: remote.GCSResumable{Threshold: remote.GCSChunkUnit, Chunk: remote.GCSChunkUnit}}
		remote.SetGCSBase(&o, asGoogle(s))
		g, err := remote.OpenGCS(context.Background(), o)
		if err != nil {
			t.Fatal(err)
		}
		return g
	})
	var media, chunks, starts int
	for _, s := range servers {
		for _, r := range s.Requests() {
			if r.Host != host || r.Auth != "Bearer tok-user" {
				t.Fatalf("a request to %q with %q", r.Host, r.Auth)
			}
			session := r.Query.Get("upload_id") != ""
			if got := r.Query.Get("userProject"); session != (got == "") || !session && got != "billed-project" {
				t.Fatalf("%s %s: userProject %q", r.Method, r.Path, got)
			}
			switch {
			case session:
				chunks++
			case r.Query.Get("uploadType") == "resumable":
				starts++
			case r.Query.Get("alt") == "media":
				media++
				if !strings.HasPrefix(r.Path, "/download/storage/v1/b/") {
					t.Fatalf("media on %s", r.Path)
				}
			}
		}
	}
	if media == 0 || chunks == 0 || starts == 0 {
		t.Fatalf("%d media reads, %d session starts, %d chunks", media, starts, chunks)
	}
}

// The default endpoint keeps its routes, and sends no userProject unless
// one is set.
func TestGCSDefaultEndpointRoutes(t *testing.T) {
	ts := newTokenServer(t)
	s := gcsfake.NewTLS(t)
	s.Token = "tok-user"
	o := remote.GCSOptions{Bucket: testBucket, CredentialsFile: writeCreds(t, userCreds(ts.URL+"/token"), 0o600), Retry: fastRetry}
	remote.SetGCSBase(&o, asGoogle(s))
	g, err := remote.OpenGCS(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := put(t, g, "k", "v"); err != nil {
		t.Fatal(err)
	}
	if data, err := remote.ReadAll(context.Background(), g, "k"); err != nil || string(data) != "v" {
		t.Fatalf("read %q, %v", data, err)
	}
	for _, r := range s.Requests() {
		if r.Host != "storage.googleapis.com" || r.Query.Has("userProject") {
			t.Fatalf("%s %s on %s: %v", r.Method, r.Path, r.Host, r.Query)
		}
		if r.Query.Get("alt") == "media" && !strings.HasPrefix(r.Path, "/storage/v1/b/") {
			t.Fatalf("media on %s", r.Path)
		}
	}
	// A requester-pays bucket without a user project: GCS's own answer.
	s.RequesterPays(testBucket, "billed-project")
	_, err = g.Exists(context.Background(), "k")
	var ge *remote.GCSError
	if err == nil || !strings.Contains(err.Error(), "requester pays") || !errors.As(err, &ge) || ge.Reason != "userProjectMissing" {
		t.Fatalf("no user project: %v", err)
	}
}

// Another origin gets no token without consent for exactly it: the open
// fails before the credentials are even read, so nothing is sent.
func TestGCSEndpointConsent(t *testing.T) {
	s := gcsfake.NewTLS(t)
	missing := filepath.Join(t.TempDir(), "gone.json")
	for _, c := range []struct{ endpoint, consent string }{
		{s.URL, ""},
		{s.URL, s.URL + "0"},
		{s.URL, "https://storage.googleapis.com"},
		{"http://" + strings.TrimPrefix(s.URL, "https://"), "http://" + strings.TrimPrefix(s.URL, "https://")},
	} {
		o := remote.GCSOptions{Bucket: testBucket, Endpoint: c.endpoint, TokenEndpointConsent: c.consent, CredentialsFile: missing}
		if _, err := remote.OpenGCS(context.Background(), o); !errors.Is(err, remote.ErrEndpoint) {
			t.Errorf("%s with consent %q: %v", c.endpoint, c.consent, err)
		}
	}
	if n := len(s.Requests()); n != 0 {
		t.Fatalf("%d requests", n)
	}
	// With consent, it is used, credentials and all.
	ts := newTokenServer(t)
	s.Token = "tok-user"
	g, err := remote.OpenGCS(context.Background(), tlsFake(s, remote.GCSOptions{Bucket: testBucket, CredentialsFile: writeCreds(t, userCreds(ts.URL+"/token"), 0o600), Retry: fastRetry}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := put(t, g, "k", "v"); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.OpenGCS(context.Background(), remote.GCSOptions{Bucket: testBucket, UserProject: "Bad"}); err == nil {
		t.Fatal("a bad user project opened")
	}
}

// The token transport refuses a request off the endpoint before asking
// for a token, and a session elsewhere (another port, user information)
// is refused without quoting it.
func TestGCSTokenPinned(t *testing.T) {
	var hit atomic.Int32
	elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit.Add(1) }))
	defer elsewhere.Close()
	ts := newTokenServer(t)
	s := gcsfake.NewTLS(t)
	s.Token = "tok-user"
	o := tlsFake(s, remote.GCSOptions{Bucket: testBucket, CredentialsFile: writeCreds(t, userCreds(ts.URL+"/token"), 0o600), Retry: fastRetry,
		Resumable: remote.GCSResumable{Threshold: remote.GCSChunkUnit, Chunk: remote.GCSChunkUnit}})
	remote.SetGCSBase(&o, elsewhere.Client().Transport) // trusts both: one certificate
	g, err := remote.OpenGCS(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, elsewhere.URL+"/upload?upload_id=SECRETID", nil)
	// (net/http quotes the URL; the backend's own calls drop it.)
	if _, err := remote.GCSDo(g, req); err == nil || !strings.Contains(err.Error(), "off the remote's endpoint") {
		t.Fatalf("a request elsewhere: %v", err)
	}
	host := strings.TrimPrefix(s.URL, "https://")
	for _, loc := range []string{elsewhere.URL, "https://user@" + host, "//" + host, "https://" + host + "/#frag"} {
		s.SessionURL = loc
		data := bytes.Repeat([]byte("x"), 2*remote.GCSChunkUnit)
		created, err := g.PutIfAbsent(context.Background(), "k", bytes.NewReader(data))
		if err == nil || created || strings.Contains(err.Error(), "upload_id") || strings.Contains(err.Error(), loc) {
			t.Fatalf("session at %q: %v, %v", loc, created, err)
		}
	}
	if hit.Load() != 0 {
		t.Fatal("a request went to the other host")
	}
}

// An endpoint refused for its user information or query is never
// quoted: either may hold a secret.
func TestGCSEndpointErrorRedacted(t *testing.T) {
	for _, raw := range []string{"https://user:s3cret@storage.googleapis.com", "https://storage.googleapis.com/?sig=s3cret", "https://h/#s3cret", "http://s3cret.example"} {
		_, err := remote.CanonicalGCSEndpoint(raw)
		if err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: %v", raw, err)
		}
	}
}
