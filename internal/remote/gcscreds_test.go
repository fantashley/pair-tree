package remote_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/remote/gcsfake"
)

// secret appears in every fake credential and token answer, so a test
// can check no error repeats it.
const secret = "s3cr3t-do-not-print"

// tokenServer is a fake OAuth token endpoint and IAM Credentials API:
// a refresh token grant answers "tok-user", a JWT grant "tok-sa", and
// generateAccessToken with tok-user answers "tok-imp". refuse makes
// every answer a 400 whose body holds the secret.
type tokenServer struct {
	*httptest.Server
	refuse, badCode bool
}

func newTokenServer(t *testing.T) *tokenServer {
	ts := &tokenServer{}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ts.refuse {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			code := "invalid_grant"
			if ts.badCode {
				code = "x-" + secret
			}
			w.Write([]byte(`{"error":"` + code + `","error_description":"` + secret + `"}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, ":generateAccessToken") {
			if r.Header.Get("Authorization") != "Bearer tok-user" {
				http.Error(w, "no source token "+secret, http.StatusUnauthorized)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"accessToken": "tok-imp", "expireTime": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
			return
		}
		r.ParseForm()
		tok := ""
		switch r.Form.Get("grant_type") {
		case "refresh_token":
			if r.Form.Get("refresh_token") == "refresh-"+secret {
				tok = "tok-user"
			}
		case "urn:ietf:params:oauth:grant-type:jwt-bearer":
			if r.Form.Get("assertion") != "" {
				tok = "tok-sa"
			}
		}
		if tok == "" {
			http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 3600})
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(remote.AllowCredentialEndpoints(ts.URL+"/token", ts.URL+"/"))
	return ts
}

func writeCreds(t *testing.T, v any, mode os.FileMode) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "creds.json")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func userCreds(tokenURI string) map[string]any {
	m := map[string]any{"type": "authorized_user", "client_id": "id", "client_secret": "cs-" + secret, "refresh_token": "refresh-" + secret}
	if tokenURI != "" {
		m["token_uri"] = tokenURI
	}
	return m
}

func serviceAccountCreds(t *testing.T, tokenURI string) map[string]any {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return map[string]any{"type": "service_account", "client_email": "sa@p.iam.gserviceaccount.com", "private_key_id": "k", "private_key": string(pemKey), "token_uri": tokenURI}
}

func impersonatedCreds(iamBase, tokenURI string) map[string]any {
	return map[string]any{
		"type":                              "impersonated_service_account",
		"service_account_impersonation_url": iamBase + "v1/projects/-/serviceAccounts/sa@p.iam.gserviceaccount.com:generateAccessToken",
		"source_credentials":                userCreds(tokenURI),
	}
}

func TestCredentialsFileChecks(t *testing.T) {
	ts := newTokenServer(t)
	tok := ts.URL + "/token"
	good := []struct {
		name string
		v    any
		mode os.FileMode
	}{
		{"user", userCreds(tok), 0o600},
		{"user, Google's default endpoint", userCreds(""), 0o600},
		{"user, Google's endpoint", userCreds("https://oauth2.googleapis.com/token"), 0o600},
		{"user, readable by others", userCreds(""), 0o644},
		{"read-only", userCreds(""), 0o400},
		{"service account", serviceAccountCreds(t, tok), 0o600},
		{"impersonation", impersonatedCreds(ts.URL+"/", ""), 0o600},
	}
	for _, c := range good {
		p := writeCreds(t, c.v, c.mode)
		if _, typ, err := remote.ReadCredentialsFile(p); err != nil {
			t.Errorf("%s: %v", c.name, err)
		} else if typ == "" {
			t.Errorf("%s: no type", c.name)
		}
	}
	noRefresh := userCreds("")
	delete(noRefresh, "refresh_token")
	noKey := serviceAccountCreds(t, tok)
	delete(noKey, "private_key")
	installed := userCreds("")
	installed["installed"] = map[string]any{"client_id": "x", "client_secret": "y"}
	saSource := impersonatedCreds(ts.URL+"/", "")
	saSource["source_credentials"] = serviceAccountCreds(t, tok)
	badIAM := impersonatedCreds("https://evil.example/", "")
	badIAM["service_account_impersonation_url"] = "https://evil.example/" + secret
	unknownSource := impersonatedCreds(ts.URL+"/", "")
	unknownSource["source_credentials"] = map[string]any{"type": secret}
	numericField := userCreds("")
	numericField["project_id"] = 42
	badKey := serviceAccountCreds(t, tok)
	badKey["private_key"] = "-----BEGIN PRIVATE KEY-----\nbm90IGEga2V5\n-----END PRIVATE KEY-----\n"
	badIAMPath := impersonatedCreds(ts.URL+"/", "")
	badIAMPath["service_account_impersonation_url"] = ts.URL + "/v1/projects/-/serviceAccounts/sa:signBlob"
	foreignSource := impersonatedCreds(ts.URL+"/", "https://evil.example/token")
	noSource := impersonatedCreds(ts.URL+"/", "")
	delete(noSource, "source_credentials")
	bad := []struct {
		name string
		v    any
		mode os.FileMode
		want string
	}{
		{"group-writable", userCreds(""), 0o620, "writable by others"},
		{"world-writable", userCreds(""), 0o602, "writable by others"},
		{"no type", map[string]any{"client_id": "x"}, 0o600, "no type"},
		{"external account", map[string]any{"type": "external_account", "audience": "a"}, 0o600, "type external_account"},
		{"gdch", map[string]any{"type": "gdch_service_account"}, 0o600, "type gdch_service_account"},
		{"unknown type", map[string]any{"type": "x-" + secret}, 0o600, "an unknown type"},
		{"numeric field", numericField, 0o600, "project_id"},
		{"bad key", badKey, 0o600, "private_key"},
		{"OAuth client", installed, 0o600, "OAuth client"},
		{"OAuth client alone", map[string]any{"web": map[string]any{"client_id": "x"}}, 0o600, "OAuth client"},
		{"no refresh token", noRefresh, 0o600, "refresh_token"},
		{"no private key", noKey, 0o600, "private_key"},
		{"foreign token endpoint", userCreds("https://evil.example/token?k=" + secret), 0o600, "isn't Google's"},
		{"foreign IAM endpoint", badIAM, 0o600, "impersonation endpoint"},
		{"unknown source type", unknownSource, 0o600, "an unknown type"},
		{"another IAM method", badIAMPath, 0o600, "impersonation endpoint"},
		{"service account source", saSource, 0o600, "only authorized_user"},
		{"foreign source endpoint", foreignSource, 0o600, "isn't Google's"},
		{"no source", noSource, 0o600, "source_credentials"},
	}
	for _, c := range bad {
		p := writeCreds(t, c.v, c.mode)
		_, _, err := remote.ReadCredentialsFile(p)
		if !errors.Is(err, remote.ErrCredentialsFile) || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), p) {
			t.Errorf("%s: %v (want %q)", c.name, err, c.want)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error shows the file's contents: %v", c.name, err)
		}
	}
	dir := t.TempDir()
	notJSON := filepath.Join(dir, "x.json")
	os.WriteFile(notJSON, []byte("refresh-"+secret), 0o600)
	for _, c := range []struct{ path, want string }{
		{filepath.Join(dir, "missing.json"), "is missing"},
		{dir, "isn't a regular file"},
		{notJSON, "isn't a JSON credentials file"},
		{"creds.json", "isn't an absolute path"},
	} {
		_, _, err := remote.ReadCredentialsFile(c.path)
		if !errors.Is(err, remote.ErrCredentialsFile) || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v (want %q)", c.path, err, c.want)
		}
	}
	var ce *remote.CredentialsFileError
	if _, _, err := remote.ReadCredentialsFile(filepath.Join(dir, "missing.json")); !errors.As(err, &ce) || !ce.Missing {
		t.Errorf("a missing file isn't marked missing: %v", err)
	}
	// A FIFO with no writer is refused at once, not waited on.
	fifo := filepath.Join(dir, "fifo.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, _, err := remote.ReadCredentialsFile(fifo); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "isn't a regular file") {
			t.Errorf("a FIFO: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reading a FIFO hung")
	}
	// A link is followed, and the target is what is checked.
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(writeCreds(t, userCreds(""), 0o666), link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := remote.ReadCredentialsFile(link); err == nil || !strings.Contains(err.Error(), "writable by others") {
		t.Errorf("a link to a writable file: %v", err)
	}
}

func TestGCSCredentialsFile(t *testing.T) {
	ts := newTokenServer(t)
	tok := ts.URL + "/token"
	// Application Default Credentials name another account, which the
	// fake refuses: a remote with a file of its own never uses them.
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", writeCreds(t, map[string]any{"type": "authorized_user", "client_id": "id", "client_secret": "cs", "refresh_token": "work", "token_uri": tok}, 0o600))
	for _, c := range []struct {
		name  string
		v     any
		token string
	}{
		{"user", userCreds(tok), "tok-user"},
		{"service account", serviceAccountCreds(t, tok), "tok-sa"},
		{"impersonation", impersonatedCreds(ts.URL+"/", tok), "tok-imp"},
	} {
		s := gcsfake.New(t)
		s.Token = c.token
		g, err := remote.OpenGCS(context.Background(), remote.GCSOptions{Bucket: testBucket, Endpoint: s.URL, Retry: fastRetry, CredentialsFile: writeCreds(t, c.v, 0o600)})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if _, err := g.PutIfAbsent(context.Background(), "k", strings.NewReader("v")); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if ok, err := g.Exists(context.Background(), "k"); err != nil || !ok {
			t.Fatalf("%s: Exists: %v, %v", c.name, ok, err)
		}
	}
	// A file that fails its checks fails the open: no fallback.
	if _, err := remote.OpenGCS(context.Background(), remote.GCSOptions{Bucket: testBucket, Endpoint: ts.URL, CredentialsFile: filepath.Join(t.TempDir(), "gone.json")}); !errors.Is(err, remote.ErrCredentialsFile) {
		t.Fatalf("a missing file: %v", err)
	}
	// A refused token request shows the status and OAuth error code, not
	// the answer's body.
	ts.refuse = true
	for i, v := range []any{userCreds(tok), impersonatedCreds(ts.URL+"/", tok), userCreds(tok)} {
		ts.badCode = i == 2
		s := gcsfake.New(t)
		p := writeCreds(t, v, 0o600)
		g, err := remote.OpenGCS(context.Background(), remote.GCSOptions{Bucket: testBucket, Endpoint: s.URL, Retry: fastRetry, CredentialsFile: p})
		if err != nil {
			t.Fatal(err)
		}
		_, err = g.Exists(context.Background(), "k")
		var te *remote.TokenError
		if !errors.As(err, &te) || te.Path != p || !strings.Contains(err.Error(), p) {
			t.Fatalf("a refused token: %v", err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("a refused token's error shows the answer: %v", err)
		}
		if i == 0 && !strings.Contains(err.Error(), "HTTP 400, invalid_grant") ||
			i == 2 && !strings.HasSuffix(err.Error(), "refused (HTTP 400)") {
			t.Fatalf("a refused token's error: %v", err)
		}
		if s.Count(gcsfake.OpStat) != 0 {
			t.Fatal("a request went out without a token")
		}
	}
}
