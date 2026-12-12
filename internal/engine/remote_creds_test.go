package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/remote/gcsfake"
	"github.com/fantashley/pair-tree/internal/store"
)

// credsScene is a PairDB with two GCS buckets on fakes, each accepting
// one account's token: "personal-b" the personal file's, "work-b"
// Application Default Credentials'.
type credsScene struct {
	e        *Engine
	personal string // the personal account's credentials file
	work     *gcsfake.Server
	home     *gcsfake.Server
}

func newCredsScene(t *testing.T) *credsScene {
	t.Helper()
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		tok := map[string]string{"personal": "tok-personal", "work": "tok-work"}[r.Form.Get("refresh_token")]
		if tok == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 3600})
	}))
	t.Cleanup(tokens.Close)
	t.Cleanup(remote.AllowCredentialEndpoints(tokens.URL, tokens.URL+"/"))
	dir := t.TempDir()
	write := func(name, refresh string) string {
		p := filepath.Join(dir, name)
		data := `{"type":"authorized_user","client_id":"id","client_secret":"cs","refresh_token":"` + refresh + `","token_uri":"` + tokens.URL + `"}`
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", write("adc.json", "work"))
	st, err := store.Open(filepath.Join(t.TempDir(), "pairdb"))
	if err != nil {
		t.Fatal(err)
	}
	sc := &credsScene{e: New(st), personal: write("personal.json", "personal"), work: gcsfake.NewTLS(t), home: gcsfake.NewTLS(t)}
	sc.work.Token, sc.home.Token = "tok-work", "tok-personal"
	sc.e.gcsOptions = func(o *remote.GCSOptions) {
		// The fakes are origins of their own, allowed to get tokens.
		f := sc.work
		if o.Bucket == "personal-b" {
			f = sc.home
		}
		o.Endpoint, o.TokenEndpointConsent, o.Transport = f.URL, f.URL, f.Client().Transport
		o.Retry = remote.GCSRetry{Initial: time.Millisecond, Max: 4 * time.Millisecond, Attempt: 5 * time.Second}
	}
	return sc
}

func TestRemoteCredentialsFile(t *testing.T) {
	sc := newCredsScene(t)
	e, ctx := sc.e, context.Background()
	// Without its own file, the personal bucket refuses the default
	// (work) account.
	if _, err := e.RemoteAdd(ctx, "personal", "gs://personal-b/pairdb"); err == nil {
		t.Fatal("added the personal remote with the work account")
	}
	c, err := e.RemoteAddWith(ctx, "personal", "gs://personal-b/pairdb", RemoteAddOptions{Credentials: sc.personal})
	if err != nil {
		t.Fatal(err)
	}
	if c.CredentialsFile != sc.personal {
		t.Fatalf("config %+v", c)
	}
	if _, err := e.RemoteAdd(ctx, "work", "gs://work-b/pairdb"); err != nil {
		t.Fatal(err)
	}
	// remote.json keeps the path, never the contents.
	raw, err := os.ReadFile(filepath.Join(e.s.Root(), "remotes", "personal", "remote.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"credentials_file"`) || strings.Contains(string(raw), "refresh") {
		t.Fatalf("remote.json = %s", raw)
	}
	for _, name := range []string{"personal", "work"} {
		res, err := e.RemoteStatus(ctx, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if want := map[string]string{"personal": sc.personal}[name]; res.CredentialsFile != want || res.Kind != RemoteKindGCS {
			t.Fatalf("%s: status %+v", name, res)
		}
	}

	// A folder remote takes no credentials file.
	folder := filepath.Join(t.TempDir(), "folder")
	if _, err := e.RemoteAddWith(ctx, "f", folder, RemoteAddOptions{Credentials: sc.personal}); !errors.Is(err, ErrNotGCS) {
		t.Fatalf("folder remote with credentials: %v", err)
	}
	if _, err := e.RemoteAdd(ctx, "f", folder); err != nil {
		t.Fatal(err)
	}
	if _, err := e.RemoteSetCredentials(ctx, "f", sc.personal); !errors.Is(err, ErrNotGCS) {
		t.Fatalf("setting a folder remote's credentials: %v", err)
	}

	// A file that fails its checks is refused, the setting unchanged.
	bad := filepath.Join(t.TempDir(), "bad.json")
	os.WriteFile(bad, []byte(`{"type":"external_account"}`), 0o600)
	for _, p := range []string{bad, filepath.Join(t.TempDir(), "missing.json")} {
		if _, err := e.RemoteSetCredentials(ctx, "personal", p); !errors.Is(err, remote.ErrCredentialsFile) || !strings.Contains(err.Error(), "remote personal") {
			t.Fatalf("setting %s: %v", p, err)
		}
		if got, _ := e.Remote("personal"); got.CredentialsFile != sc.personal {
			t.Fatalf("a refused file changed the setting: %+v", got)
		}
	}
	if _, err := e.RemoteAddWith(ctx, "other", "gs://personal-b/x", RemoteAddOptions{Credentials: bad}); !errors.Is(err, remote.ErrCredentialsFile) {
		t.Fatalf("add with a bad file: %v", err)
	}
	if _, err := e.Remote("other"); !errors.Is(err, ErrNoRemote) {
		t.Fatalf("a refused add left a remote: %v", err)
	}

	// Back to Application Default Credentials: the personal bucket
	// refuses them; the file again: it works.
	if c, err := e.RemoteSetCredentials(ctx, "personal", ""); err != nil || c.CredentialsFile != "" {
		t.Fatalf("clearing: %+v, %v", c, err)
	}
	if _, err := e.RemoteStatus(ctx, "personal"); err == nil {
		t.Fatal("the work account read the personal remote")
	}
	if _, err := e.RemoteSetCredentials(ctx, "personal", sc.personal); err != nil {
		t.Fatal(err)
	}

	// The file goes missing: every use fails, naming the remote, the
	// file and how to make one, with no fallback; the configuration
	// still reads, and can be fixed without reaching the remote.
	moved := sc.personal + ".moved"
	if err := os.Rename(sc.personal, moved); err != nil {
		t.Fatal(err)
	}
	_, err = e.RemoteStatus(ctx, "personal")
	if !errors.Is(err, remote.ErrCredentialsFile) || !strings.Contains(err.Error(), "remote personal") ||
		!strings.Contains(err.Error(), sc.personal) || !strings.Contains(err.Error(), "CLOUDSDK_CONFIG") {
		t.Fatalf("status with the file missing: %v", err)
	}
	if _, err := e.RemotePush(ctx, "personal", PushOptions{}); !errors.Is(err, remote.ErrCredentialsFile) {
		t.Fatalf("push with the file missing: %v", err)
	}
	if _, err := e.RemotePull(ctx, "personal", PullOptions{}); !errors.Is(err, remote.ErrCredentialsFile) {
		t.Fatalf("pull with the file missing: %v", err)
	}
	if all, err := e.Remotes(); err != nil || len(all) != 3 {
		t.Fatalf("remotes: %v, %v", all, err)
	}
	sc.home.Close() // fixing the setting needs no network
	if _, err := e.RemoteSetCredentials(ctx, "personal", moved); err != nil {
		t.Fatal(err)
	}
}
