package gitx_test

import (
	"testing"
	"time"

	"github.com/fantashley/pair-tree/internal/gittest"
	"github.com/fantashley/pair-tree/internal/gitx"
)

func TestReflogExpiry(t *testing.T) {
	gittest.Setup(t)
	r := gittest.Init(t)
	repo, err := gitx.Open(ctx, r.Dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	check := func(want time.Time) {
		t.Helper()
		got, err := repo.ReflogExpiry(ctx, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("ReflogExpiry = %v, %v; want %v", got, err, want)
		}
	}
	check(now.AddDate(0, 0, -30)) // the defaults: 90 and 30 days
	r.Git("config", "gc.reflogExpireUnreachable", "never")
	check(now.AddDate(0, 0, -90))
	r.Git("config", "gc.reflogExpire", "never")
	check(time.Time{})
	r.Git("config", "gc.reflogExpireUnreachable", "now")
	check(now)
	r.Git("config", "gc.reflogExpireUnreachable", "never")
	r.Git("config", "gc.refs/heads/*.reflogExpireUnreachable", "now")
	r.Git("config", "gc.main.reflogExpire", "now")
	r.Git("config", "gc.x*.reflogExpire", "now")
	check(time.Time{}) // not HEAD's
	r.Git("config", "gc.HEAD.reflogExpireUnreachable", "now")
	check(now)
	r.Git("config", "--unset", "gc.HEAD.reflogExpireUnreachable")
	r.Git("config", "gc.H*.reflogExpire", "now")
	check(now)
	r.Git("config", "gc.[[:upper:]]EAD.reflogExpire", "now") // wildmatch classes: counts
	r.Git("config", "--unset", "gc.H*.reflogExpire")
	check(now)
	r.Git("config", "--unset", "gc.[[:upper:]]EAD.reflogExpire")
	r.Git("config", "gc.reflogExpireUnreachable", "2026-01-01")
	if got, err := repo.ReflogExpiry(ctx, now); err != nil || got.Year() != 2026 {
		t.Errorf("ReflogExpiry = %v, %v", got, err)
	}
}
