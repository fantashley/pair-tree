package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/engine"
	"github.com/fantashley/pair-tree/internal/gittest"
)

// TestRemoteCLI carries a thread between two PairDBs through a folder
// remote, as the README's walkthrough does.
func TestRemoteCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Git("remote", "add", "origin", "https://example.com/team/proj.git")
	shared := filepath.Join(t.TempDir(), "shared")
	homeA, homeB := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")

	// Machine A records a thread and pushes it.
	t.Setenv("PAIRTREE_HOME", homeA)
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "carried", "--worktree", wt)
	thread := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, "sync", "--agent", "claude-code", dir)
	// --kind must agree with the target; neither reaches a bucket.
	mustFail(t, "--kind gcs", "remote", "add", "--kind", "gcs", "shared", shared)
	mustFail(t, "--kind folder", "remote", "add", "--kind", "folder", "shared", "gs://some-bucket/p")
	mustRun(t, "remote", "add", "--kind", "folder", "shared", shared)
	mustFail(t, "--all", "remote", "push")
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "local only") || !strings.Contains(out, "t/"+thread) {
		t.Fatalf("status before push:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "push", "--all", "--dry-run")
	if !strings.HasPrefix(out, "would publish") {
		t.Fatalf("dry run: %s", out)
	}
	mustFail(t, "--jobs must be at least 1", "remote", "push", "--all", "--jobs", "0")
	out, _ = mustRun(t, "remote", "push", "--all", "--jobs", "3")
	if !strings.Contains(out, "as generation 1") {
		t.Fatalf("push: %s", out)
	}
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "in sync") {
		t.Fatalf("status after push:\n%s", out)
	}

	// Machine B pulls it.
	t.Setenv("PAIRTREE_HOME", homeB)
	mustRun(t, "remote", "add", "shared", shared)
	out, _ = mustRun(t, "remote", "list")
	if !strings.HasPrefix(out, "shared\tfolder\t") {
		t.Fatalf("list: %s", out)
	}
	out, _ = mustRun(t, "remote", "pull", "--dry-run")
	if !strings.HasPrefix(out, "would pull") {
		t.Fatalf("dry run: %s", out)
	}
	mustFail(t, "--jobs must be at least 1", "remote", "pull", "--jobs", "-1")
	out, _ = mustRun(t, "--json", "remote", "pull", "--jobs", "1")
	var res engine.PullResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("pull --json %s: %v", out, err)
	}
	if res.Gen != 1 || len(res.Imported) == 0 {
		t.Fatalf("pull: %s", out)
	}
	out, _ = mustRun(t, "thread", "show", thread)
	if !strings.Contains(out, "carried") {
		t.Fatalf("thread show on b:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "pull")
	if !strings.Contains(out, "nothing new") {
		t.Fatalf("second pull: %s", out)
	}

	// Both rename the thread: its log diverges. Pull refuses and says
	// what --fork does; --fork splits.
	mustRun(t, "thread", "rename", thread, "renamed on b")
	t.Setenv("PAIRTREE_HOME", homeA)
	mustRun(t, "thread", "rename", thread, "renamed on a")
	mustRun(t, "remote", "push", "--all")
	t.Setenv("PAIRTREE_HOME", homeB)
	mustFail(t, "remote pull --fork", "remote", "pull")
	out, _ = mustRun(t, "remote", "pull", "--fork")
	if !strings.Contains(out, "forked t/"+thread) {
		t.Fatalf("pull --fork: %s", out)
	}
	out, _ = mustRun(t, "thread", "show", thread)
	if !strings.Contains(out, "renamed on a") {
		t.Fatalf("the original after the split:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "push", "--all")
	if !strings.Contains(out, "as generation 3") {
		t.Fatalf("push after the split: %s", out)
	}

	mustRun(t, "remote", "remove", "shared")
	mustFail(t, "no such remote", "remote", "pull", "shared")
}

// TestRemotePushSelectionCLI pushes a project from inside its checkout
// and a thread by ID, and refuses the ambiguous and contradictory forms.
func TestRemotePushSelectionCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Git("remote", "add", "origin", "https://example.com/team/proj.git")
	shared := filepath.Join(t.TempDir(), "shared")
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "a"))
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "in the project", "--worktree", wt)
	thread := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "private")
	private := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	mustRun(t, "remote", "add", "shared", shared)

	mustFail(t, "--project=proj_x", "remote", "push", "--project", "proj_x")
	mustFail(t, "--project=proj_x", "remote", "push", "shared", "--project", "proj_x")
	mustFail(t, "give it alone", "remote", "push", "--all", "--thread", thread)
	mustFail(t, "a selection", "remote", "push", "--dry-run")
	mustFail(t, "not found", "remote", "push", "--thread", "thread_nosuchthread0")

	t.Chdir(dir)
	out, _ = mustRun(t, "remote", "push", "--project", "--dry-run")
	if !strings.HasPrefix(out, "would publish") || !strings.Contains(out, "t/"+thread+": selected") || strings.Contains(out, private) {
		t.Fatalf("dry run:\n%s", out)
	}
	out, _ = mustRun(t, "--json", "remote", "push", "--project")
	var res engine.PushResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Gen != 1 || len(res.Included) == 0 {
		t.Fatalf("push --project: %s (%v)", out, err)
	}
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "local only") || !strings.Contains(out, "t/"+private) {
		t.Fatalf("status:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "push", "--thread", private)
	if !strings.Contains(out, "as generation 2") {
		t.Fatalf("push --thread: %s", out)
	}
}

// TestRemotePullSelectionCLI pulls a project of a remote, then the rest.
func TestRemotePullSelectionCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Git("remote", "add", "origin", "https://example.com/team/proj.git")
	shared := filepath.Join(t.TempDir(), "shared")
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "a"))
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "in the project", "--worktree", wt)
	thread := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "private")
	private := strings.TrimSpace(out)
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "push", "--all")

	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "b"))
	mustRun(t, "remote", "add", "shared", shared)
	mustFail(t, "give it alone", "remote", "pull", "--all", "--thread", thread)
	t.Chdir(r.Dir)
	out, _ = mustRun(t, "remote", "pull", "--project", "--dry-run")
	if !strings.HasPrefix(out, "would pull") || !strings.Contains(out, "t/"+thread+": selected") || strings.Contains(out, private) {
		t.Fatalf("dry run:\n%s", out)
	}
	mustRun(t, "remote", "pull", "--project")
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "pulled to 0, read to 1") || !strings.Contains(out, "t/"+private) || !strings.Contains(out, "behind") {
		t.Fatalf("status after a selected pull:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "pull")
	if !strings.HasPrefix(out, "pulled shared") {
		t.Fatalf("whole pull: %s", out)
	}
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "pulled to 1\n") {
		t.Fatalf("status after a whole pull:\n%s", out)
	}
}

// TestRemoteProjectsCLI limits a remote to one project: push --all sends
// only that project's history, naming another refuses, and the list can
// be printed, changed and removed.
func TestRemoteProjectsCLI(t *testing.T) {
	gittest.Setup(t)
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "home"))
	rp, rq := repo(t), repo(t)
	rp.Git("remote", "add", "origin", "https://example.com/me/dotfiles.git")
	rq.Git("remote", "add", "origin", "https://example.com/work/service.git")
	out, _ := mustRun(t, "worktree", "create", rp.Dir)
	wp := strings.TrimSpace(out)
	mustRun(t, "thread", "create", "--title", "dotfiles", "--worktree", wp)
	out, _ = mustRun(t, "worktree", "create", rq.Dir)
	wq := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "service", "--worktree", wq)
	tq := strings.TrimSpace(out)
	out, _ = mustRun(t, "--json", "worktree", "list")
	var wts []struct {
		ID      string `json:"id"`
		Project string `json:"project"`
	}
	if err := json.Unmarshal([]byte(out), &wts); err != nil {
		t.Fatalf("worktree list %s: %v", out, err)
	}
	var q string
	for _, w := range wts {
		if w.ID == wq {
			q = w.Project
		}
	}
	if q == "" {
		t.Fatalf("no project for %s in %s", wq, out)
	}

	personal := filepath.Join(t.TempDir(), "personal")
	out, _ = mustRun(t, "remote", "add", "personal", personal, "--only-project", rp.Dir)
	if !strings.Contains(out, "limited to proj_") {
		t.Fatalf("add: %s", out)
	}
	out, _ = mustRun(t, "remote", "list")
	if !strings.Contains(out, "projects: proj_") {
		t.Fatalf("list: %s", out)
	}
	mustFail(t, "out of the remote's projects", "remote", "push", "personal", "--project="+q)
	mustFail(t, "out of the remote's projects", "remote", "push", "personal", "--thread", tq)
	out, _ = mustRun(t, "remote", "push", "personal", "--all", "--dry-run")
	if strings.Contains(out, wq) || strings.Contains(out, tq) || !strings.Contains(out, wp) {
		t.Fatalf("dry run:\n%s", out)
	}
	mustRun(t, "remote", "push", "personal", "--all")
	out, _ = mustRun(t, "remote", "status", "personal")
	if !strings.Contains(out, "limited to") || !strings.Contains(out, "3 objects left out") {
		t.Fatalf("status:\n%s", out)
	}

	out, _ = mustRun(t, "remote", "projects", "personal")
	if strings.Count(out, "proj_") != 1 {
		t.Fatalf("projects: %s", out)
	}
	mustFail(t, "don't go together", "remote", "projects", "personal", "--only-project", rp.Dir, "--unrestricted")
	mustFail(t, "goes with a change", "remote", "projects", "personal", "--discard-intent")
	out, _ = mustRun(t, "remote", "projects", "personal", "--only-project", rp.Dir, "--only-project="+q)
	if !strings.Contains(out, "limited to") || strings.Count(out, "proj_") != 2 {
		t.Fatalf("change: %s", out)
	}
	out, _ = mustRun(t, "remote", "projects", "personal", "--unrestricted")
	if !strings.Contains(out, "is unrestricted") {
		t.Fatalf("unrestricted: %s", out)
	}
	out, _ = mustRun(t, "remote", "list")
	if strings.Contains(out, "projects:") {
		t.Fatalf("list after: %s", out)
	}
}

// TestRemoteCredentialsCLI shows and changes a GCS remote's credentials
// file, which needs no network, and lists it.
func TestRemoteCredentialsCLI(t *testing.T) {
	gittest.Setup(t)
	home := filepath.Join(t.TempDir(), "pairdb")
	t.Setenv("PAIRTREE_HOME", home)
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	// A GCS remote, configured as remote add leaves it.
	if err := os.MkdirAll(filepath.Join(home, "remotes", "personal"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "remotes", "personal", "remote.json"), []byte(`{"name":"personal","kind":"gcs","bucket":"b","prefix":"p"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _ := mustRun(t, "remote", "credentials", "personal")
	if strings.TrimSpace(out) != "remote personal: credentials: ADC" {
		t.Fatalf("credentials: %q", out)
	}
	creds := filepath.Join(userHome, "gcloud", "adc.json")
	os.MkdirAll(filepath.Dir(creds), 0o700)
	if err := os.WriteFile(creds, []byte(`{"type":"authorized_user","client_id":"i","client_secret":"s","refresh_token":"r"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// ~/ is expanded even where no shell does it.
	out, _ = mustRun(t, "remote", "credentials", "personal", "--file=~/gcloud/adc.json")
	if !strings.Contains(out, creds) {
		t.Fatalf("set: %q", out)
	}
	out, _ = mustRun(t, "--json", "remote", "list")
	var list []engine.RemoteConfig
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list) != 1 || list[0].CredentialsFile != creds {
		t.Fatalf("list: %s (%v)", out, err)
	}
	out, _ = mustRun(t, "remote", "list")
	if !strings.Contains(out, "credentials: "+creds) {
		t.Fatalf("list: %q", out)
	}
	// Refusals leave the setting as it was.
	os.Chmod(creds, 0o666)
	mustFail(t, "writable by others", "remote", "credentials", "personal", "--file", creds)
	os.Chmod(creds, 0o600)
	mustFail(t, "is missing", "remote", "credentials", "personal", "--file", filepath.Join(userHome, "none.json"))
	mustFail(t, "empty", "remote", "credentials", "personal", "--file", "")
	mustFail(t, "not both", "remote", "credentials", "personal", "--file", creds, "--adc")
	out, _ = mustRun(t, "remote", "credentials", "personal")
	if !strings.Contains(out, creds) {
		t.Fatalf("after refusals: %q", out)
	}
	out, _ = mustRun(t, "remote", "credentials", "personal", "--adc")
	if !strings.Contains(out, "ADC") {
		t.Fatalf("--adc: %q", out)
	}
	// Folder remotes take none.
	folder := filepath.Join(t.TempDir(), "folder")
	mustFail(t, "only a GCS remote", "remote", "add", "f", folder, "--credentials", creds)
	mustRun(t, "remote", "add", "f", folder)
	mustFail(t, "only a GCS remote", "remote", "credentials", "f")
	mustFail(t, "only a GCS remote", "remote", "credentials", "f", "--file", creds)
}

func TestCredentialsPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd, _ := os.Getwd()
	for in, want := range map[string]string{
		"~":           home,
		"~/a/b.json":  filepath.Join(home, "a/b.json"),
		"rel.json":    filepath.Join(cwd, "rel.json"),
		"/abs/x.json": "/abs/x.json",
		"~other/x":    filepath.Join(cwd, "~other/x"),
	} {
		if got, err := credentialsPath(in); err != nil || got != want {
			t.Errorf("credentialsPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestRemoteDeleteGCCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Git("remote", "add", "origin", "https://example.com/team/proj.git")
	shared := filepath.Join(t.TempDir(), "shared")
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "a"))
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "to delete", "--worktree", wt)
	thread := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "kept")
	kept := strings.TrimSpace(out)
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "push", "--all")

	mustFail(t, "--thread T or --worktree W", "remote", "delete")
	out, _ = mustRun(t, "remote", "delete", "--thread", thread, "--dry-run")
	if !strings.Contains(out, "would delete t/"+thread) || !strings.Contains(out, "would delete w/"+wt) || !strings.Contains(out, "kept here") {
		t.Fatalf("dry run:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "delete", "--thread", thread)
	if !strings.Contains(out, "deleted t/"+thread) || !strings.Contains(out, "generation 2") {
		t.Fatalf("delete:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "status", "-v")
	if !strings.Contains(out, "deleted on the remote") || !strings.Contains(out, kept) {
		t.Fatalf("status:\n%s", out)
	}
	mustFail(t, "deleted on the remote", "remote", "push", "--thread", thread)
	out, _ = mustRun(t, "remote", "push", "--all")
	if !strings.Contains(out, "left out, deleted on the remote: t/"+thread) {
		t.Fatalf("push:\n%s", out)
	}
	// A fork of the deleted thread is left out, not refused, unless named.
	out, _ = mustRun(t, "thread", "fork", thread)
	fork := strings.Fields(out)[0]
	if !strings.HasPrefix(fork, "thread_") {
		t.Fatalf("fork:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "push", "--all")
	if !strings.Contains(out, "left out, needs history deleted on the remote: t/"+fork+": needs t/"+thread) {
		t.Fatalf("push with a fork:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "t/"+fork+" (left out of pushes: needs t/"+thread) {
		t.Fatalf("status with a fork:\n%s", out)
	}
	mustFail(t, "deleted on the remote", "remote", "push", "--thread", fork)
	out, _ = mustRun(t, "remote", "gc", "--dry-run")
	if !strings.Contains(out, "would retire") || !strings.Contains(out, "would remove 0 blobs") {
		t.Fatalf("gc dry run:\n%s", out)
	}
	out, _ = mustRun(t, "--json", "remote", "gc", "--grace", "0s")
	var res engine.RemoteGCResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Gen != 3 || len(res.Deleted) == 0 || len(res.Deleted) != len(res.Retired) {
		t.Fatalf("gc: %s (%v)", out, err)
	}
	out, _ = mustRun(t, "remote", "gc")
	if !strings.Contains(out, "removed 0 blobs, 0 starts, 0 batches") {
		t.Fatalf("gc again:\n%s", out)
	}
	mustFail(t, "negative", "remote", "gc", "--grace", "-1s")

	// Applying the delete here: the fork keeps the thread until it goes.
	mustFail(t, "--apply-deletes needs a whole pull", "remote", "pull", "--apply-deletes", "--thread", kept)
	out, _ = mustRun(t, "remote", "pull", "--apply-deletes", "--dry-run")
	if !strings.Contains(out, "kept here, deleted on the remote: t/"+thread+", w/"+wt) || !strings.Contains(out, "needed: t/"+fork+" is a fork of t/"+thread) {
		t.Fatalf("apply dry run:\n%s", out)
	}
	mustRun(t, "thread", "delete", fork, "--force")
	out, _ = mustRun(t, "remote", "status", "-v")
	if !strings.Contains(out, "t/"+thread+" (the copy here is what was deleted") {
		t.Fatalf("status before the apply:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "pull", "--apply-deletes")
	if !strings.Contains(out, "removed here, deleted on the remote: t/"+thread+", w/"+wt) {
		t.Fatalf("apply:\n%s", out)
	}
	mustFail(t, "not found", "thread", "show", thread)
}

func TestRemoteGCSSettingsCLI(t *testing.T) {
	gittest.Setup(t)
	home := filepath.Join(t.TempDir(), "pairdb")
	t.Setenv("PAIRTREE_HOME", home)
	// A GCS remote, configured as remote add leaves it.
	if err := os.MkdirAll(filepath.Join(home, "remotes", "personal"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(home, "remotes", "personal", "remote.json")
	if err := os.WriteFile(cfg, []byte(`{"name":"personal","kind":"gcs","bucket":"b","prefix":"p"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _ := mustRun(t, "remote", "gcs", "personal")
	if !strings.Contains(out, "endpoint: https://storage.googleapis.com (the default)") || !strings.Contains(out, "user project: none") {
		t.Fatalf("show: %q", out)
	}
	out, _ = mustRun(t, "remote", "gcs", "personal", "--endpoint", "https://Storage.us-east1.rep.googleapis.com/", "--user-project", "billed-project")
	if !strings.Contains(out, "endpoint: https://storage.us-east1.rep.googleapis.com\n") || !strings.Contains(out, "user project: billed-project") {
		t.Fatalf("set: %q", out)
	}
	if raw, _ := os.ReadFile(cfg); !strings.Contains(string(raw), `"kind": "gcs2"`) {
		t.Fatalf("stored: %s", raw)
	}
	out, _ = mustRun(t, "--json", "remote", "list")
	var list []engine.RemoteConfig
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list) != 1 || list[0].Kind != engine.RemoteKindGCS ||
		list[0].Endpoint != "https://storage.us-east1.rep.googleapis.com" || list[0].UserProject != "billed-project" {
		t.Fatalf("list: %s (%v)", out, err)
	}
	out, _ = mustRun(t, "remote", "list")
	if !strings.Contains(out, "\tgcs\t") || !strings.Contains(out, "endpoint: https://storage.us-east1.rep.googleapis.com") || !strings.Contains(out, "user project: billed-project") {
		t.Fatalf("list: %q", out)
	}
	// Another origin needs consent, for itself only.
	mustFail(t, "--allow-token-to-endpoint", "remote", "gcs", "personal", "--endpoint", "https://10.0.0.5")
	mustFail(t, "goes with", "remote", "gcs", "personal", "--allow-token-to-endpoint")
	mustFail(t, "https://", "remote", "gcs", "personal", "--endpoint", "http://storage.googleapis.com")
	mustFail(t, "invalid user project", "remote", "gcs", "personal", "--user-project", "No")
	out, _ = mustRun(t, "--json", "remote", "gcs", "personal", "--endpoint", "https://10.0.0.5:443", "--allow-token-to-endpoint")
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || got["endpoint"] != "https://10.0.0.5" || got["token_endpoint_consent"] != "https://10.0.0.5" || got["user_project"] != "billed-project" {
		t.Fatalf("json: %s (%v)", out, err)
	}
	out, _ = mustRun(t, "remote", "gcs", "personal")
	if !strings.Contains(out, "tokens allowed") {
		t.Fatalf("consent shown: %q", out)
	}
	// Empty values clear; nothing set is kind gcs again.
	mustRun(t, "remote", "gcs", "personal", "--endpoint", "", "--user-project", "")
	if raw, _ := os.ReadFile(cfg); strings.Contains(string(raw), "gcs2") || strings.Contains(string(raw), "endpoint") {
		t.Fatalf("cleared: %s", raw)
	}
	// A folder remote takes none.
	mustFail(t, "only a GCS remote", "remote", "add", "f", filepath.Join(t.TempDir(), "r"), "--user-project", "billed-project")
}

func TestRemoteCompactCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Git("remote", "add", "origin", "https://example.com/team/proj.git")
	shared := filepath.Join(t.TempDir(), "shared")
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "a"))
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	mustRun(t, "thread", "create", "--title", "one", "--worktree", wt)
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "push", "--all")

	out, _ = mustRun(t, "remote", "compact", "--dry-run")
	if !strings.Contains(out, "shared at generation 1") || !strings.Contains(out, "would write checkpoint 2 (a new compaction generation)") {
		t.Fatalf("dry run:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "compact")
	if !strings.Contains(out, "wrote checkpoint 2") || !strings.Contains(out, "generation 2 is the remote's fence") {
		t.Fatalf("compact:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "compact")
	if !strings.Contains(out, "checkpoint 2 is the newest: nothing new to compact") {
		t.Fatalf("compact again:\n%s", out)
	}
	mustRun(t, "thread", "create", "--title", "two")
	mustRun(t, "remote", "push", "--all")
	out, _ = mustRun(t, "--json", "remote", "compact")
	var res engine.RemoteCompactResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Gen != 4 || res.Checkpoint != 4 || res.Fence != 2 || len(res.Deleted) != 2 {
		t.Fatalf("compact: %s (%v)", out, err)
	}
	mustFail(t, "negative", "remote", "compact", "--grace", "-1s")
	mustFail(t, "at least 1", "remote", "compact", "--jobs", "0")
	// Another machine starts from the checkpoint.
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "b"))
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "pull")
	out, _ = mustRun(t, "thread", "list")
	if !strings.Contains(out, "one") || !strings.Contains(out, "two") {
		t.Fatalf("threads after a pull from the checkpoint:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "in sync") && !strings.Contains(out, "generation 4") {
		t.Fatalf("status:\n%s", out)
	}
}

// TestRemoteTombstoneCLI: remote delete --tombstone of a forked thread,
// its listing, status, and a new machine's pull.
// TestRemoteTrimCLI: trim-tombstones cuts a tombstone's log after the
// batch its fork starts from, and says what set the cut.
func TestRemoteTrimCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Git("remote", "add", "origin", "https://example.com/team/proj.git")
	shared := filepath.Join(t.TempDir(), "shared")
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "a"))
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "to delete", "--worktree", wt)
	thread := strings.TrimSpace(out)
	dir := filepath.Join(t.TempDir(), "co")
	mustRun(t, "worktree", "mount", wt, dir)
	record := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustRun(t, "sync", dir, "--agent", "claude-code")
	}
	record("one.txt")
	out, _ = mustRun(t, "thread", "fork", thread)
	fork := strings.Fields(out)[0]
	record("two.txt")
	record("three.txt")
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "push", "--all")

	out, _ = mustRun(t, "remote", "trim-tombstones")
	if !strings.Contains(out, "0 tombstones") || !strings.Contains(out, "nothing to trim") {
		t.Fatalf("trim without tombstones:\n%s", out)
	}
	mustRun(t, "remote", "delete", "--thread", thread, "--tombstone")
	out, _ = mustRun(t, "remote", "trim-tombstones", "--dry-run")
	if !strings.Contains(out, "1 tombstone") || !strings.Contains(out, "would cut w/"+wt+" from ") || !strings.Contains(out, "the fork origin of w/") || strings.Contains(out, "wrote generation") {
		t.Fatalf("dry run:\n%s", out)
	}
	out, _ = mustRun(t, "--json", "remote", "trim-tombstones")
	var res engine.RemoteTrimResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Gen == 0 || len(res.Trimmed) != 1 || res.Trimmed[0].Key != "w/"+wt || res.Trimmed[0].Batches >= res.Trimmed[0].Was {
		t.Fatalf("trim: %s (%v)", out, err)
	}
	out, _ = mustRun(t, "remote", "trim-tombstones")
	if !strings.Contains(out, "nothing to trim") {
		t.Fatalf("trim again:\n%s", out)
	}
	mustRun(t, "remote", "gc", "--grace", "0s")
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "tombstoned on the remote w/"+wt) {
		t.Fatalf("status:\n%s", out)
	}
	mustFail(t, "at least 1", "remote", "trim-tombstones", "--jobs", "0")
	mustFail(t, "format 6 only", "remote", "compact", "--format", "5")
	mustRun(t, "remote", "compact", "--format", "6")

	// A new machine gets the fork, which replays from what was kept.
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "b"))
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "pull")
	mustRun(t, "thread", "show", fork)
	mustFail(t, "", "thread", "show", thread)
	out, _ = mustRun(t, "remote", "status", "-v")
	if !strings.Contains(out, "tombstoned on the remote w/"+wt) {
		t.Fatalf("status there:\n%s", out)
	}
}

func TestRemoteTombstoneCLI(t *testing.T) {
	gittest.Setup(t)
	r := repo(t)
	r.Git("remote", "add", "origin", "https://example.com/team/proj.git")
	shared := filepath.Join(t.TempDir(), "shared")
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "a"))
	out, _ := mustRun(t, "worktree", "create", r.Dir)
	wt := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "create", "--title", "to delete", "--worktree", wt)
	thread := strings.TrimSpace(out)
	out, _ = mustRun(t, "thread", "fork", thread)
	fork := strings.Fields(out)[0]
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "push", "--all")
	// Another machine has it all, and no checkout.
	homeA, homeC := os.Getenv("PAIRTREE_HOME"), filepath.Join(t.TempDir(), "c")
	t.Setenv("PAIRTREE_HOME", homeC)
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "pull")
	t.Setenv("PAIRTREE_HOME", homeA)

	mustFail(t, "forked from w/"+wt, "remote", "delete", "--thread", thread)
	mustFail(t, "or pass --tombstone", "remote", "delete", "--thread", thread)
	out, _ = mustRun(t, "remote", "delete", "--thread", thread, "--tombstone", "--dry-run")
	if !strings.Contains(out, "would delete t/"+thread) || !strings.Contains(out, "would tombstone w/"+wt) || !strings.Contains(out, "kept: t/"+fork+" descends from t/"+thread) ||
		!strings.Contains(out, "recorded for its forks: it belonged to proj_") {
		t.Fatalf("dry run:\n%s", out)
	}
	out, _ = mustRun(t, "--json", "remote", "delete", "--thread", thread, "--tombstone")
	var res engine.RemoteDeleteResult
	if err := json.Unmarshal([]byte(out), &res); err != nil || len(res.Objs) != 1 || len(res.Tombstoned) != 1 || res.Tombstoned[0].Key != "w/"+wt || len(res.Descendants) != 1 || len(res.Objs[0].Placed) != 1 {
		t.Fatalf("delete: %s (%v)", out, err)
	}
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "tombstoned on the remote w/"+wt+" (its history there is frozen at") || !strings.Contains(out, "deleted on the remote") {
		t.Fatalf("status:\n%s", out)
	}
	mustFail(t, "tombstoned on the remote", "remote", "push", "--worktree", wt)
	mustFail(t, "tombstoned on the remote", "remote", "delete", "--worktree", wt)
	out, _ = mustRun(t, "remote", "push", "--all")
	if !strings.Contains(out, "left out, tombstoned on the remote: w/"+wt) || strings.Contains(out, "needs history") {
		t.Fatalf("push:\n%s", out)
	}
	mustRun(t, "remote", "gc", "--grace", "0s")

	// With a checkout the unit stays, and its worktree is said to be
	// what it is here: live.
	mustRun(t, "worktree", "mount", wt, filepath.Join(t.TempDir(), "co"))
	out, _ = mustRun(t, "remote", "pull", "--apply-deletes")
	if !strings.Contains(out, "kept here, deleted on the remote: t/"+thread+"; left as it is here, a tombstone on the remote: w/"+wt) ||
		!strings.Contains(out, "w/"+wt+" has a checkout at") || strings.Contains(out, "kept as a tombstone") {
		t.Fatalf("apply with a checkout:\n%s", out)
	}
	mustRun(t, "thread", "show", thread)

	// Without one, the apply does here what the remote did: the thread
	// goes, its worktree stays as a tombstone.
	t.Setenv("PAIRTREE_HOME", homeC)
	out, _ = mustRun(t, "remote", "pull", "--apply-deletes", "--dry-run")
	if !strings.Contains(out, "would remove here, deleted on the remote: t/"+thread+"; would keep as a tombstone, as on the remote: w/"+wt) {
		t.Fatalf("dry apply:\n%s", out)
	}
	mustRun(t, "thread", "show", thread)
	out, _ = mustRun(t, "--json", "remote", "pull", "--apply-deletes")
	var pulled engine.PullResult
	if err := json.Unmarshal([]byte(out), &pulled); err != nil || len(pulled.Applied) != 1 || pulled.Applied[0].Thread != thread || len(pulled.Applied[0].Tombstoned) != 1 || pulled.Applied[0].Tombstoned[0] != wt {
		t.Fatalf("apply: %s (%v)", out, err)
	}
	mustFail(t, "", "thread", "show", thread)
	mustRun(t, "thread", "show", fork)
	out, _ = mustRun(t, "worktree", "list")
	if strings.Contains(out, wt) {
		t.Fatalf("the tombstone is listed:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "pull", "--apply-deletes")
	if strings.Contains(out, "deleted on the remote") {
		t.Fatalf("applied twice:\n%s", out)
	}
	t.Setenv("PAIRTREE_HOME", homeA)

	// A new machine gets the fork and the tombstone.
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "b"))
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "pull")
	out, _ = mustRun(t, "thread", "list")
	if strings.Contains(out, "to delete") && !strings.Contains(out, fork) {
		t.Fatalf("threads there:\n%s", out)
	}
	mustFail(t, "", "thread", "show", thread)
	mustRun(t, "thread", "show", fork)
	out, _ = mustRun(t, "remote", "status", "-v")
	if !strings.Contains(out, "tombstoned on the remote w/"+wt) {
		t.Fatalf("status there:\n%s", out)
	}

	// The fork deleted too: the tombstone goes with it.
	out, _ = mustRun(t, "remote", "delete", "--thread", fork)
	if !strings.Contains(out, "deleted w/"+wt) || !strings.Contains(out, "a tombstone nothing the remote keeps needs any more") {
		t.Fatalf("second delete:\n%s", out)
	}
}

// TestRemotePublishJoinCLI: a join is published, another machine's pull
// applies it, and a fresh machine gets one project.
func TestRemotePublishJoinCLI(t *testing.T) {
	gittest.Setup(t)
	clone := func(url string) string {
		r := gittest.Init(t)
		r.Write("a.txt", "a\n", 0o644)
		r.Commit("one")
		r.Git("remote", "add", "origin", url)
		return r.Dir
	}
	shared := filepath.Join(t.TempDir(), "shared")
	homeA, homeB, homeC := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b"), filepath.Join(t.TempDir(), "c")
	t.Setenv("PAIRTREE_HOME", homeA)
	aliased := clone("github-personal:o/r")
	mustRun(t, "adopt", aliased)
	canon := clone("https://github.com/o/r")
	mustRun(t, "adopt", canon)
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "push", "--all")
	t.Setenv("PAIRTREE_HOME", homeB)
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "pull")
	out, _ := mustRun(t, "project", "list")
	if strings.Count(out, "worktree") != 2 {
		t.Fatalf("b's projects before:\n%s", out)
	}

	t.Setenv("PAIRTREE_HOME", homeA)
	mustRun(t, "project", "endpoint", aliased, "--url", "git@github.com:o/r.git")
	out, _ = mustRun(t, "--json", "project", "join", aliased, canon, "--clone", aliased)
	var joined engine.ProjectJoin
	if err := json.Unmarshal([]byte(out), &joined); err != nil || joined.Dropped == "" {
		t.Fatalf("join: %s (%v)", out, err)
	}
	d, s := joined.Dropped, joined.Survivor
	mustRun(t, "remote", "push", "--all")
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "joined here, not on the remote: project "+d+" into "+s) || !strings.Contains(out, "remote publish-join shared "+d+" "+s) {
		t.Fatalf("status before:\n%s", out)
	}
	mustFail(t, "isn't a project ID", "remote", "publish-join", "shared", aliased, s)
	mustFail(t, "isn't joined into", "remote", "publish-join", "shared", s, d)
	mustFail(t, "at least 1", "remote", "publish-join", "shared", d, s, "--jobs", "0")
	out, _ = mustRun(t, "remote", "publish-join", "shared", d, s, "--dry-run")
	if !strings.Contains(out, "would publish the join of "+d+" into "+s) {
		t.Fatalf("dry run:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "publish-join", "shared", d, s)
	if !strings.Contains(out, "published the join of "+d+" into "+s+" to shared: generation 3") || !strings.Contains(out, "older versions of pair-tree no longer read shared") {
		t.Fatalf("publish:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "publish-join", "shared", d, s)
	if !strings.Contains(out, "already joins") {
		t.Fatalf("publish again:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "joined on the remote: project "+d+" into "+s+" (generation 3)\n") || strings.Contains(out, "joined here, not") {
		t.Fatalf("status after:\n%s", out)
	}

	// b holds both: its pull joins them.
	t.Setenv("PAIRTREE_HOME", homeB)
	out, _ = mustRun(t, "remote", "status")
	if !strings.Contains(out, "not applied here: pair-tree remote pull shared applies it") {
		t.Fatalf("b's status:\n%s", out)
	}
	mustFail(t, "pair-tree remote pull shared", "remote", "push", "--all")
	out, _ = mustRun(t, "remote", "pull", "--dry-run")
	if !strings.Contains(out, "would join "+d+" into "+s+" (the remote joined them)") || !strings.Contains(out, "applies that join first") {
		t.Fatalf("b's dry run:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "pull")
	if !strings.Contains(out, "shared joined two projects; joined "+d+" into "+s+" (the remote joined them)") {
		t.Fatalf("b's pull:\n%s", out)
	}
	out, _ = mustRun(t, "project", "list")
	if strings.Count(out, "worktrees") != 1 || !strings.Contains(out, "2 worktrees") || !strings.Contains(out, "joined into "+s) {
		t.Fatalf("b's projects after:\n%s", out)
	}
	mustRun(t, "remote", "push", "--all")

	// A machine pulling for the first time gets one project.
	t.Setenv("PAIRTREE_HOME", homeC)
	mustRun(t, "remote", "add", "shared", shared)
	out, _ = mustRun(t, "remote", "pull")
	if !strings.Contains(out, "joined "+d+" into "+s) {
		t.Fatalf("c's pull:\n%s", out)
	}
	out, _ = mustRun(t, "project", "list")
	if strings.Count(out, "worktrees") != 1 || !strings.Contains(out, "2 worktrees") || !strings.Contains(out, "joined into "+s) {
		t.Fatalf("c's projects:\n%s", out)
	}
}

// TestRemotePublishJoinsCLI: several joins named in one run.
func TestRemotePublishJoinsCLI(t *testing.T) {
	gittest.Setup(t)
	clone := func(url string) string {
		r := gittest.Init(t)
		r.Write("a.txt", "a\n", 0o644)
		r.Commit("one")
		r.Git("remote", "add", "origin", url)
		return r.Dir
	}
	shared := filepath.Join(t.TempDir(), "shared")
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "a"))
	personal, work, canon := clone("github-personal:o/r"), clone("github-work:o/r"), clone("https://github.com/o/r")
	for _, dir := range []string{personal, work, canon} {
		mustRun(t, "adopt", dir)
	}
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "push", "--all")
	var pairs []string
	for _, dir := range []string{personal, work} {
		mustRun(t, "project", "endpoint", dir, "--url", "git@github.com:o/r.git")
		out, _ := mustRun(t, "--json", "project", "join", dir, canon, "--clone", dir)
		var joined engine.ProjectJoin
		if err := json.Unmarshal([]byte(out), &joined); err != nil || joined.Dropped == "" {
			t.Fatalf("join: %s (%v)", out, err)
		}
		pairs = append(pairs, joined.Dropped, joined.Survivor)
	}
	mustRun(t, "remote", "push", "--all")
	s := pairs[1]

	mustFail(t, "each join as its two project IDs", "remote", "publish-join", "shared", pairs[0], pairs[1], pairs[2])
	mustFail(t, "each join as its two project IDs", "remote", "publish-join", "shared")
	// Checked before anything is published.
	mustFail(t, "isn't joined into", "remote", "publish-join", "shared", pairs[0], s, s, pairs[2])
	mustFail(t, "named as joined twice", "remote", "publish-join", "shared", pairs[0], s, pairs[0], s)
	out, _ := mustRun(t, "remote", "status", "shared")
	if strings.Count(out, "joined here, not on the remote") != 2 {
		t.Fatalf("status before:\n%s", out)
	}
	// A remote that refuses the first pair (it holds nothing yet): what
	// stopped and what wasn't tried is said in both forms.
	mustRun(t, "remote", "add", "empty", filepath.Join(t.TempDir(), "empty"))
	toEmpty := append([]string{"remote", "publish-join", "empty"}, pairs...)
	code, out, errs := run(t, toEmpty...)
	if code == 0 || out != "" || !strings.Contains(errs, "the join of "+pairs[0]+" into "+s+" was not published:") ||
		!strings.Contains(errs, "not tried: the join of "+pairs[2]+" into "+s) || !strings.Contains(errs, "push it first") {
		t.Fatalf("to an empty remote: %d %q %q", code, out, errs)
	}
	code, out, errs = run(t, append([]string{"--json"}, toEmpty...)...)
	var stopped engine.RemoteJoinsPublished
	if err := json.Unmarshal([]byte(out), &stopped); code == 0 || err != nil || stopped.Published == nil || len(stopped.Published) != 0 ||
		stopped.Stopped == nil || stopped.Stopped.Dropped != pairs[0] || stopped.Stopped.State != engine.JoinNotPublished ||
		len(stopped.Left) != 1 || stopped.Left[0].Dropped != pairs[2] || !strings.Contains(errs, "push it first") {
		t.Fatalf("to an empty remote, as JSON: %d %q %q (%v)", code, out, errs, err)
	}
	// One pair alone prints nothing but the error, as it always did.
	mustFail(t, "push it first", "--json", "remote", "publish-join", "empty", pairs[0], s)

	args := append([]string{"remote", "publish-join", "shared"}, pairs...)
	out, _ = mustRun(t, append(args, "--dry-run")...)
	if strings.Count(out, "would publish the join of ") != 2 || strings.Contains(out, "older versions") {
		t.Fatalf("dry run:\n%s", out)
	}
	out, _ = mustRun(t, args...)
	if !strings.Contains(out, "published the join of "+pairs[0]+" into "+s+" to shared: generation 3\n") ||
		!strings.Contains(out, "published the join of "+pairs[2]+" into "+s+" to shared: generation 4\n") ||
		strings.Count(out, "older versions of pair-tree no longer read shared") != 1 {
		t.Fatalf("publish:\n%s", out)
	}
	out, _ = mustRun(t, append([]string{"--json"}, args...)...)
	var all engine.RemoteJoinsPublished
	if err := json.Unmarshal([]byte(out), &all); err != nil || len(all.Published) != 2 || !all.Published[0].Already || !all.Published[1].Already {
		t.Fatalf("publish again: %s (%v)", out, err)
	}
	out, _ = mustRun(t, "remote", "status", "shared")
	if strings.Count(out, "joined on the remote: project ") != 2 || strings.Contains(out, "joined here, not") {
		t.Fatalf("status after:\n%s", out)
	}

	// A machine pulling for the first time gets one project.
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "b"))
	mustRun(t, "remote", "add", "shared", shared)
	mustRun(t, "remote", "pull")
	out, _ = mustRun(t, "project", "list")
	if strings.Count(out, "worktrees") != 1 || !strings.Contains(out, "3 worktrees") {
		t.Fatalf("b's projects:\n%s", out)
	}
}

func TestRemoteMaintainCLI(t *testing.T) {
	gittest.Setup(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	r.Commit("one")
	r.Git("remote", "add", "origin", "https://example.com/o/r")
	t.Setenv("PAIRTREE_HOME", filepath.Join(t.TempDir(), "a"))
	mustRun(t, "adopt", r.Dir)
	mustRun(t, "remote", "add", "shared", filepath.Join(t.TempDir(), "shared"))
	mustRun(t, "remote", "push", "--all")

	out, _ := mustRun(t, "remote", "maintain", "shared")
	if !strings.Contains(out, "is off") {
		t.Fatalf("before:\n%s", out)
	}
	mustFail(t, "at most every 24h", "remote", "maintain", "shared", "--gc", "--every", "1h")
	mustFail(t, "at least 24h", "remote", "maintain", "shared", "--gc", "--grace", "1h")
	// Given as 0, they are below the least too, not the defaults.
	mustFail(t, "at most every 24h", "remote", "maintain", "shared", "--gc", "--every", "0s")
	mustFail(t, "at least 24h", "remote", "maintain", "shared", "--gc", "--grace", "0s")
	mustFail(t, "--gc, --compact or both", "remote", "maintain", "shared", "--every", "48h")
	mustFail(t, "--off takes no other flag", "remote", "maintain", "shared", "--off", "--gc")
	mustFail(t, "no such remote", "remote", "maintain", "nope", "--gc")

	out, _ = mustRun(t, "remote", "maintain", "shared", "--gc", "--compact", "--every", "72h")
	for _, want := range []string{"automatic gc and compaction of shared every 3 days, with a grace of 24h0m0s", "gc: not run yet", "compaction: not run yet"} {
		if !strings.Contains(out, want) {
			t.Fatalf("on: no %q in\n%s", want, out)
		}
	}
	// The worker, as a sync would start it.
	mustRun(t, "remote", "auto-run")
	out, _ = mustRun(t, "remote", "maintain", "shared")
	for _, want := range []string{"last gc: ok", "next gc: in ", "last compaction: skipped", "never been compacted", "pair-tree remote compact shared"} {
		if !strings.Contains(out, want) {
			t.Fatalf("after a run: no %q in\n%s", want, out)
		}
	}
	out, _ = mustRun(t, "remote", "status", "shared")
	if !strings.Contains(out, "automatic gc and compaction of shared") || !strings.Contains(out, "last gc: ok") {
		t.Fatalf("status:\n%s", out)
	}
	out, _ = mustRun(t, "--json", "remote", "maintain", "shared")
	var st engine.MaintenanceStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil || st.Setting == nil || !st.Setting.GC || st.GC == nil || st.GC.Last.Outcome != engine.AutoOK || st.Compact == nil || !st.Compact.Last.Person {
		t.Fatalf("json: %s (%v)", out, err)
	}
	// The first compaction is a person's; then the worker's are.
	mustRun(t, "remote", "compact", "shared")

	out, _ = mustRun(t, "remote", "maintain", "shared", "--off")
	if !strings.Contains(out, "is off") {
		t.Fatalf("off:\n%s", out)
	}
	out, _ = mustRun(t, "remote", "status", "shared")
	if strings.Contains(out, "automatic") {
		t.Fatalf("status after off:\n%s", out)
	}
}
