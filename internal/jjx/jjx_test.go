package jjx

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/fantashley/pair-tree/internal/gittest"
)

func TestParseVersion(t *testing.T) {
	for in, want := range map[string]Version{
		"jj 0.47.1\n":           {0, 47, 1},
		"jj 0.38.0-abcdef12345": {0, 38, 0},
		"jj 1.2.3":              {1, 2, 3},
	} {
		got, ok := ParseVersion(in)
		if !ok || got != want {
			t.Errorf("%q: %v %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "jj nightly", "git 2.0.0", "jj 0.38"} {
		if _, ok := ParseVersion(in); ok {
			t.Errorf("%q parsed", in)
		}
	}
	if !(Version{0, 37, 9}).Less(MinVersion) || (Version{0, 38, 0}).Less(MinVersion) || (Version{1, 0, 0}).Less(MinVersion) {
		t.Error("Less")
	}
}

func TestTOMLString(t *testing.T) {
	for in, want := range map[string]string{
		`O'Brien "Q"`:         `"O'Brien \"Q\""`,
		"latest(main@origin)": `"latest(main@origin)"`,
		"true":                `"true"`,
		"a<b>&c\\d\n":         `"a<b>&c\\d\n"`,
		"del\x7f\x01":         `"del\u007f\u0001"`,
	} {
		if got := TOMLString(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}

func TestWarnings(t *testing.T) {
	stderr := "Done importing changes from the underlying Git repo.\n" +
		"Warning: Refused to snapshot some files:\n" +
		"  big.bin: 2.0MiB (2097152 bytes); the maximum size allowed is 1.0MiB\n" +
		"Hint: This is to prevent large files from being added by accident.\n" +
		"  more hint\n" +
		"Warning: Another one\n" +
		"Initialized repo in \".\"\n"
	want := []string{
		"Refused to snapshot some files: big.bin: 2.0MiB (2097152 bytes); the maximum size allowed is 1.0MiB",
		"Another one",
	}
	if got := Warnings(stderr); !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
}

// TestCommitOriginsWithoutOperation: a commit rewritten from one that
// existed before jj was set up has a predecessor no operation made: it
// is left out, and the rewritten commit's origin is still read.
func TestCommitOriginsWithoutOperation(t *testing.T) {
	gittest.Setup(t)
	gittest.RequireJJ(t)
	r := gittest.Init(t)
	r.Write("a.txt", "a\n", 0o644)
	old := r.Commit("a")
	gittest.JJ(t, r.Dir, "git", "init", "--colocate")
	gittest.JJ(t, r.Dir, "describe", "-r", "@-", "-m", "a2")
	j, err := Find(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	origins, err := j.CommitOrigins(context.Background(), r.Dir, "@-")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := origins[old]; ok {
		t.Errorf("the commit from before jj has an origin: %+v", origins)
	}
	if len(origins) != 1 {
		t.Fatalf("origins %+v", origins)
	}
	for _, o := range origins {
		if !strings.HasPrefix(o.Description, "describe commit ") {
			t.Errorf("origin %+v", o)
		}
	}
}
