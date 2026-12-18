package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/remote"
	"github.com/fantashley/pair-tree/internal/remote/gcsfake"
)

const (
	regionalEndpoint = "https://storage.us-east1.rep.googleapis.com"
	billedProject    = "billed-project"
)

// useGCSFakeSeen is useGCSFake, keeping the options each open was given
// before the fake replaced the endpoint.
func useGCSFakeSeen(e *Engine, s *gcsfake.Server, seen *[]remote.GCSOptions) {
	e.gcsOptions = func(o *remote.GCSOptions) {
		*seen = append(*seen, *o)
		o.Endpoint = s.URL
		o.Client = s.Client()
		o.Retry = remote.GCSRetry{Initial: time.Millisecond, Max: 4 * time.Millisecond, Attempt: 5 * time.Second}
	}
}

// diskKind is the kind remote.json stores for the remote name.
func diskKind(t *testing.T, e *Engine, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(e.s.Root(), "remotes", name, "remote.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c.Kind
}

// A requester-pays bucket through a regional endpoint: the remote is
// added and used with its settings on both machines, every open is
// given them, and remote.json stores them as kind gcs2.
func TestRemoteGCSSettingsRoundTrip(t *testing.T) {
	s := gcsfake.New(t)
	s.RequesterPays(gcsTestBucket, billedProject)
	s.RefusePlainMedia = true
	a, b, _ := twoMachines(t)
	ctx := context.Background()
	var seen []remote.GCSOptions
	for _, m := range []*machine{a, b} {
		if err := m.e.RemoteRemove(ctx, "shared"); err != nil {
			t.Fatal(err)
		}
		useGCSFakeSeen(m.e, s, &seen)
	}
	// Without the project, GCS's refusal says how to name it.
	if _, err := a.e.RemoteAdd(ctx, "shared", "gs://"+gcsTestBucket+"/team"); err == nil ||
		!strings.Contains(err.Error(), "requester pays") || !strings.Contains(err.Error(), "--user-project ID") {
		t.Fatalf("add without a project: %v", err)
	}
	seen = nil
	skip := len(s.Requests())
	for _, m := range []*machine{a, b} {
		c, err := m.e.RemoteAddWith(ctx, "shared", "gs://"+gcsTestBucket+"/team", RemoteAddOptions{Endpoint: regionalEndpoint + "/", UserProject: billedProject})
		if err != nil {
			t.Fatal(err)
		}
		if c.Kind != RemoteKindGCS || c.Endpoint != regionalEndpoint || c.UserProject != billedProject || c.TokenEndpointConsent != "" {
			t.Fatalf("config %+v", c)
		}
		if k := diskKind(t, m.e, "shared"); k != remoteKindGCS2 {
			t.Fatalf("stored as %q", k)
		}
		if c, err := m.e.Remote("shared"); err != nil || c.Kind != RemoteKindGCS || c.Endpoint != regionalEndpoint {
			t.Fatalf("read back %+v, %v", c, err)
		}
	}
	wt, thread, co := a.start(t)
	a.work(t, thread, co, "src/feature.go", "package main\n")
	if res := a.push(t); res.Gen != 1 {
		t.Fatalf("push: %+v", res)
	}
	b.pull(t)
	sameHistory(t, a, b)
	wantStates(t, b, map[string]string{worktreeKey(wt): RemoteInSync, threadKey(thread): RemoteInSync})
	st, err := a.e.RemoteStatus(ctx, "shared")
	if err != nil || st.Endpoint != regionalEndpoint || st.UserProject != billedProject {
		t.Fatalf("status %+v, %v", st, err)
	}
	if len(seen) == 0 {
		t.Fatal("no open")
	}
	for _, o := range seen {
		if o.Endpoint != regionalEndpoint || o.UserProject != billedProject || o.TokenEndpointConsent != "" {
			t.Fatalf("opened with %+v", o)
		}
	}
	media := 0
	for _, r := range s.Requests()[skip:] {
		if r.Query.Get("upload_id") == "" && r.Query.Get("userProject") != billedProject {
			t.Fatalf("%s %s without the project", r.Method, r.Path)
		}
		if r.Query.Get("alt") == "media" {
			media++
		}
	}
	if media == 0 {
		t.Fatal("no media read")
	}
}

func TestRemoteSetGCS(t *testing.T) {
	a, _, _ := twoMachinesGCS(t)
	ctx := context.Background()
	str := func(v string) *string { return &v }
	set := func(s GCSSettings) (*GCSSettingsChanged, error) { return a.e.RemoteSetGCS(ctx, "shared", s) }
	const other = "https://10.1.2.3:8443"

	// Showing changes nothing.
	if res, err := set(GCSSettings{}); err != nil || res.Config.hasGCSSettings() || diskKind(t, a.e, "shared") != RemoteKindGCS {
		t.Fatalf("show: %+v, %v", res, err)
	}
	for _, c := range []struct {
		s    GCSSettings
		want error
	}{
		{GCSSettings{AllowTokenToEndpoint: true}, ErrConsentNeedsEndpoint},
		{GCSSettings{Endpoint: str(regionalEndpoint), AllowTokenToEndpoint: true}, ErrConsentNeedsEndpoint},
		{GCSSettings{Endpoint: str(other)}, remote.ErrEndpointNotAllowed},
		{GCSSettings{Endpoint: str("http://storage.googleapis.com")}, remote.ErrEndpoint},
		{GCSSettings{UserProject: str("Bad Project")}, nil},
	} {
		_, err := set(c.s)
		if err == nil || c.want != nil && !errors.Is(err, c.want) {
			t.Errorf("%+v: %v", c.s, err)
		}
	}
	// Consent is stored as the canonical origin, kept while the endpoint
	// stays, and needed again to set it again.
	res, err := set(GCSSettings{Endpoint: str("https://10.1.2.3:8443/"), AllowTokenToEndpoint: true})
	if err != nil || res.Config.Endpoint != other || res.Config.TokenEndpointConsent != other || diskKind(t, a.e, "shared") != remoteKindGCS2 {
		t.Fatalf("consent: %+v, %v", res, err)
	}
	if res, err := set(GCSSettings{UserProject: str(billedProject)}); err != nil || res.Config.TokenEndpointConsent != other || res.Config.UserProject != billedProject {
		t.Fatalf("project: %+v, %v", res, err)
	}
	if _, err := set(GCSSettings{Endpoint: str(other)}); !errors.Is(err, remote.ErrEndpointNotAllowed) {
		t.Fatalf("again without consent: %v", err)
	}
	if res, err := set(GCSSettings{Endpoint: str(regionalEndpoint)}); err != nil || res.Config.TokenEndpointConsent != "" || res.Config.Endpoint != regionalEndpoint {
		t.Fatalf("a Google endpoint: %+v, %v", res, err)
	}
	// The default endpoint is stored as none; clearing everything is
	// kind gcs again.
	if res, err := set(GCSSettings{Endpoint: str("https://storage.googleapis.com"), UserProject: str("")}); err != nil || res.Config.hasGCSSettings() || diskKind(t, a.e, "shared") != RemoteKindGCS {
		t.Fatalf("cleared: %+v, %v", res, err)
	}

	// A folder remote takes none of them.
	if _, err := a.e.RemoteAddWith(ctx, "folder", filepath.Join(t.TempDir(), "r"), RemoteAddOptions{UserProject: billedProject}); !errors.Is(err, ErrNotGCSSettings) {
		t.Fatalf("folder add: %v", err)
	}
	if _, err := a.e.RemoteAdd(ctx, "folder", filepath.Join(t.TempDir(), "r")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemoteSetGCS(ctx, "folder", GCSSettings{UserProject: str(billedProject)}); !errors.Is(err, ErrNotGCSSettings) {
		t.Fatalf("folder: %v", err)
	}
}

// Unsettled work stays with the store it was started on: an endpoint
// change refuses while a push intent or a pull journal waits; a user
// project change doesn't.
func TestRemoteSetGCSUnsettled(t *testing.T) {
	a, b, _ := twoMachinesGCS(t)
	ctx := context.Background()
	str := func(v string) *string { return &v }
	_, thread, co := a.start(t)
	a.work(t, thread, co, "f.txt", "one\n")
	a.e.step = stepStop("remote-push-intent")
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
		t.Fatal("push didn't stop")
	}
	a.e.step = nil
	if _, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{Endpoint: str(regionalEndpoint)}); !errors.Is(err, ErrPushIntentHere) {
		t.Fatalf("endpoint under an intent: %v", err)
	}
	if _, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{UserProject: str(billedProject)}); err != nil {
		t.Fatalf("project under an intent: %v", err)
	}
	res, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{Endpoint: str(regionalEndpoint), DiscardIntent: true})
	if err != nil || res.Intent != "discarded" || res.Config.Endpoint != regionalEndpoint {
		t.Fatalf("discarded: %+v, %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(a.e.s.Root(), "remotes", "shared", "push-pending.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("intent left: %v", err)
	}
	// The push publishes everything again.
	if res := a.push(t); res.Gen != 1 {
		t.Fatalf("push: %+v", res)
	}
	// An intent whose generation the old endpoint has is recorded, not
	// dropped.
	a.work(t, thread, co, "f.txt", "two\n")
	a.e.step = stepStop("remote-push-gen")
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
		t.Fatal("push didn't stop")
	}
	a.e.step = nil
	res, err = a.e.RemoteSetGCS(ctx, "shared", GCSSettings{Endpoint: str(""), DiscardIntent: true})
	if err != nil || res.Intent != "published" || res.Gen != 2 || res.Config.Endpoint != "" {
		t.Fatalf("published: %+v, %v", res, err)
	}
	if rec, _ := a.e.readReceipt("shared"); rec.Gen != 2 {
		t.Fatalf("receipt %d", rec.Gen)
	}

	b.e.step = stepStop("remote-pull-append")
	if _, err := b.e.RemotePull(ctx, "shared", PullOptions{}); err == nil {
		t.Fatal("pull didn't stop")
	}
	b.e.step = nil
	if _, err := b.e.RemoteSetGCS(ctx, "shared", GCSSettings{Endpoint: str(regionalEndpoint)}); !errors.Is(err, ErrPullPendingHere) {
		t.Fatalf("endpoint under a journal: %v", err)
	}
	if _, err := b.e.RemoteSetGCS(ctx, "shared", GCSSettings{UserProject: str(billedProject)}); err != nil {
		t.Fatalf("project under a journal: %v", err)
	}
}

// An older version knows no kind gcs2; its remote projects may rewrite
// remote.json without the settings, which this version then refuses to
// open until both are set again, through an endpoint that serves the
// store this machine read.
func TestRemoteGCSSettingsLost(t *testing.T) {
	a, _, s := twoMachinesGCS(t)
	ctx := context.Background()
	str := func(v string) *string { return &v }
	// The regional endpoint serves another store, with a format marker.
	other := gcsfake.New(t)
	other.Put(gcsTestBucket, "team/pairdb/format.json", formatObject(), nil)
	a.e.gcsOptions = func(o *remote.GCSOptions) {
		f := s
		if o.Endpoint == regionalEndpoint {
			f = other
		}
		o.Endpoint, o.Client = f.URL, f.Client()
		o.Retry = remote.GCSRetry{Initial: time.Millisecond, Max: 4 * time.Millisecond, Attempt: 5 * time.Second}
	}
	if _, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{UserProject: str(billedProject)}); err != nil {
		t.Fatal(err)
	}
	_, thread, co := a.start(t)
	a.work(t, thread, co, "f.txt", "one\n")
	if res := a.push(t); res.Gen != 1 {
		t.Fatalf("push: %+v", res)
	}
	// A push is interrupted after its generation was created.
	a.work(t, thread, co, "f.txt", "two\n")
	a.e.step = stepStop("remote-push-gen")
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
		t.Fatal("push didn't stop")
	}
	a.e.step = nil
	p := filepath.Join(a.e.s.Root(), "remotes", "shared", "remote.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	// What an older version reads: an unknown kind, so it opens nothing.
	var old struct {
		Name, Kind, Bucket, Prefix string
	}
	if err := json.Unmarshal(raw, &old); err != nil || old.Kind != remoteKindGCS2 {
		t.Fatalf("old view %+v, %v", old, err)
	}
	// What an older remote projects writes back.
	rewritten, _ := json.Marshal(map[string]any{"name": old.Name, "kind": old.Kind, "bucket": old.Bucket, "prefix": old.Prefix})
	if err := os.WriteFile(p, rewritten, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); !errors.Is(err, ErrGCSSettingsLost) {
		t.Fatalf("push with lost settings: %v", err)
	}
	if _, err := a.e.Remotes(); err != nil {
		t.Fatalf("list: %v", err)
	}
	// This version's own rewrites keep the mark (remote projects,
	// which the live intent refuses here, and remote credentials save
	// through saveRemote).
	if _, err := a.e.RemoteProjects(ctx, "shared", RemoteProjectsOptions{Unrestricted: true}); !errors.Is(err, ErrPushIntentHere) {
		t.Fatalf("projects under the intent: %v", err)
	}
	if c, err := a.e.Remote("shared"); err != nil || a.e.saveRemote(c) != nil {
		t.Fatal(err)
	}
	if diskKind(t, a.e, "shared") != remoteKindGCS2 {
		t.Fatal("the mark was dropped")
	}
	if c, _ := a.e.Remote("shared"); !c.SettingsLost() {
		t.Fatal("not reported lost")
	}
	// Automatic transfers don't run on it: a mapping made before it had
	// settings is unusable, no new one is made, and its error isn't
	// retried.
	if c, _ := a.e.Remote("shared"); a.e.AutoUsable(&AutoMapping{Remote: "shared", RemoteKind: RemoteKindGCS, RemoteLocation: c.Location()}) == "" {
		t.Fatal("a mapping on the lost remote is usable")
	}
	if _, err := a.e.AutoConfigure(ctx, AutoOptions{Project: "p", Remote: "shared", Push: true}); !errors.Is(err, ErrGCSSettingsLost) {
		t.Fatalf("a mapping made on the lost remote: %v", err)
	}
	if retryable(fmt.Errorf("push: %w", ErrGCSSettingsLost)) {
		t.Fatal("lost settings retried")
	}
	// Nor does automatic maintenance: it can't be turned on (it can be
	// turned off), and a setting made before is skipped.
	if _, err := a.e.RemoteMaintain(ctx, "shared", MaintainOptions{GC: true}); !errors.Is(err, ErrGCSSettingsLost) {
		t.Fatalf("maintenance turned on for the lost remote: %v", err)
	}
	if _, err := a.e.RemoteMaintain(ctx, "shared", MaintainOptions{Off: true}); err != nil {
		t.Fatalf("maintenance turned off: %v", err)
	}
	// (With a configuration ID that matches, so only the loss refuses.)
	if c, _ := a.e.Remote("shared"); !strings.Contains(maintainUsable(&RemoteConfig{Name: c.Name, Kind: c.Kind, Bucket: c.Bucket, Prefix: c.Prefix, ConfigID: "rc_1", lost: true},
		&RemoteMaintenance{Remote: "shared", RemoteConfig: "rc_1", RemoteKind: autoKind(c), RemoteLocation: c.Location()}), "were lost") {
		t.Fatal("maintenance of the lost remote is usable")
	}
	// A partial change leaves it lost.
	for _, set := range []GCSSettings{{UserProject: str(billedProject)}, {Endpoint: str("")}, {Endpoint: str(""), DiscardIntent: true}} {
		if _, err := a.e.RemoteSetGCS(ctx, "shared", set); !errors.Is(err, ErrRestoreBoth) {
			t.Fatalf("partial %+v: %v", set, err)
		}
	}
	// An endpoint serving another store is refused, with or without
	// the discard, and nothing is saved.
	for _, discard := range []bool{false, true} {
		if _, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{Endpoint: str(regionalEndpoint), UserProject: str(billedProject), DiscardIntent: discard}); !errors.Is(err, ErrRemoteChanged) {
			t.Fatalf("another store (discard %v): %v", discard, err)
		}
		if c, _ := a.e.Remote("shared"); !c.SettingsLost() {
			t.Fatal("saved")
		}
		if _, err := os.Stat(filepath.Join(a.e.s.Root(), "remotes", "shared", "push-pending.json")); err != nil {
			t.Fatalf("intent: %v", err)
		}
	}
	// The right one isn't an endpoint change: the intent is left for
	// the next push, which records its generation.
	res, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{Endpoint: str(""), UserProject: str(billedProject)})
	if err != nil || res.Intent != "" || res.Config.SettingsLost() || res.Config.UserProject != billedProject {
		t.Fatalf("restore: %+v, %v", res, err)
	}
	if diskKind(t, a.e, "shared") != remoteKindGCS2 {
		t.Fatal("not stored with its settings")
	}
	if res, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err != nil || !res.UpToDate {
		t.Fatalf("push: %+v, %v", res, err)
	}
	if rec, _ := a.e.readReceipt("shared"); rec.Gen != 2 {
		t.Fatalf("receipt %d", rec.Gen)
	}
}

// With no generation read, nothing shows which store a restore reaches:
// an interrupted push refuses it unless --discard-intent, which settles
// the intent through the restored settings at once.
func TestRemoteGCSSettingsLostDiscard(t *testing.T) {
	a, _, _ := twoMachinesGCS(t)
	ctx := context.Background()
	str := func(v string) *string { return &v }
	if _, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{UserProject: str(billedProject)}); err != nil {
		t.Fatal(err)
	}
	_, thread, co := a.start(t)
	a.work(t, thread, co, "f.txt", "one\n")
	a.e.step = stepStop("remote-push-gen")
	if _, err := a.e.RemotePush(ctx, "shared", PushOptions{}); err == nil {
		t.Fatal("push didn't stop")
	}
	a.e.step = nil
	p := filepath.Join(a.e.s.Root(), "remotes", "shared", "remote.json")
	if err := os.WriteFile(p, []byte(`{"name":"shared","kind":"gcs2","bucket":"`+gcsTestBucket+`","prefix":"team/pairdb"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{Endpoint: str(""), UserProject: str(billedProject)}); !errors.Is(err, ErrRestoreUnverified) {
		t.Fatalf("restore without the discard: %v", err)
	}
	res, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{Endpoint: str(""), UserProject: str(billedProject), DiscardIntent: true})
	if err != nil || res.Intent != "published" || res.Gen != 1 || res.Config.UserProject != billedProject {
		t.Fatalf("restore: %+v, %v", res, err)
	}
}

// An automatic mapping is bound to the endpoint and user project it was
// set up with; one written before they existed matches the defaults.
func TestAutoMappingGCSSettings(t *testing.T) {
	a, _, _ := twoMachinesGCS(t)
	ctx := context.Background()
	str := func(v string) *string { return &v }
	m, err := a.e.AutoConfigure(ctx, AutoOptions{Project: "proj_settings1", Remote: "shared", Push: true})
	if err != nil {
		t.Fatal(err)
	}
	if why := a.e.AutoUsable(m); why != "" {
		t.Fatalf("usable: %s", why)
	}
	if _, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{UserProject: str(billedProject)}); err != nil {
		t.Fatal(err)
	}
	if why := a.e.AutoUsable(m); !strings.Contains(why, "remote auto again") {
		t.Fatalf("after a project change: %q", why)
	}
	if m, err = a.e.AutoConfigure(ctx, AutoOptions{Project: "proj_settings1", Remote: "shared", Push: true}); err != nil {
		t.Fatal(err)
	}
	if m.RemoteUserProject != billedProject || a.e.AutoUsable(m) != "" {
		t.Fatalf("mapping %+v: %s", m, a.e.AutoUsable(m))
	}
	if _, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{Endpoint: str(regionalEndpoint)}); err != nil {
		t.Fatal(err)
	}
	if why := a.e.AutoUsable(m); why == "" {
		t.Fatal("usable after an endpoint change")
	}
	// A mapping made with settings records kind gcs2, so an older
	// worker (kind and location only) never runs it once they are
	// cleared; one made without them records gcs.
	if m.RemoteKind != remoteKindGCS2 {
		t.Fatalf("mapping kind %q", m.RemoteKind)
	}
	if _, err := a.e.RemoteSetGCS(ctx, "shared", GCSSettings{Endpoint: str(""), UserProject: str("")}); err != nil {
		t.Fatal(err)
	}
	if c, _ := a.e.Remote("shared"); c.Kind == m.RemoteKind || a.e.AutoUsable(m) == "" {
		t.Fatalf("an older worker would run it: %+v", c)
	}
	if m, err = a.e.AutoConfigure(ctx, AutoOptions{Project: "proj_settings1", Remote: "shared", Push: true}); err != nil || m.RemoteKind != RemoteKindGCS || a.e.AutoUsable(m) != "" {
		t.Fatalf("default mapping %+v, %v", m, err)
	}
}
