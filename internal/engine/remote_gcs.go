package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/fantashley/pair-tree/internal/remote"
)

// A GCS remote's endpoint and billing project: docs/DESIGN.md, "GCS
// backend", Endpoint and billing project.

// ErrNotGCSSettings is returned for an endpoint or user project given to
// a remote that isn't a GCS remote.
var ErrNotGCSSettings = errors.New("only a GCS remote takes an endpoint or a user project")

// ErrConsentNeedsEndpoint is returned for --allow-token-to-endpoint
// without an endpoint that needs it.
// ErrRestoreBoth is returned for a partial change of a remote whose
// settings were lost.
var ErrRestoreBoth = errors.New(`the remote's settings were lost: restore both --endpoint and --user-project in one command ("" for the default)`)

// ErrConsentNeedsEndpoint is returned for --allow-token-to-endpoint
// without a non-Google --endpoint.
var ErrConsentNeedsEndpoint = errors.New("--allow-token-to-endpoint goes with an --endpoint that isn't one of Google's, in the same command")

// GCSSettings changes a GCS remote's settings: a nil field leaves its
// setting as it is, an empty one clears it.
type GCSSettings struct {
	// Endpoint is an https origin (canonicalized; the default endpoint is
	// stored as none).
	Endpoint *string
	// AllowTokenToEndpoint is the person's consent to send the remote's
	// OAuth tokens to Endpoint, which isn't one of Google's; required
	// for such an endpoint, refused for any other.
	AllowTokenToEndpoint bool
	// UserProject is the project billed for the remote's requests.
	UserProject *string
	// DiscardIntent lets an endpoint change settle the remote's
	// interrupted push first, through the old endpoint, as
	// RemoteProjects does.
	DiscardIntent bool
}

// apply checks s and applies it to c, reporting whether the endpoint
// changed.
func (s GCSSettings) apply(c *RemoteConfig) (bool, error) {
	if s.AllowTokenToEndpoint && s.Endpoint == nil {
		return false, ErrConsentNeedsEndpoint
	}
	changed := false
	if s.Endpoint != nil {
		ep, err := remote.CanonicalGCSEndpoint(*s.Endpoint)
		if err != nil {
			return false, err
		}
		consent := ""
		switch {
		case remote.IsGoogleEndpoint(ep):
			if s.AllowTokenToEndpoint {
				return false, ErrConsentNeedsEndpoint
			}
		case !s.AllowTokenToEndpoint:
			return false, fmt.Errorf("%w %s %w", remote.ErrEndpoint, ep, remote.ErrEndpointNotAllowed)
		default:
			consent = ep
		}
		changed = ep != c.Endpoint
		c.Endpoint, c.TokenEndpointConsent = ep, consent
	}
	if s.UserProject != nil {
		if *s.UserProject != "" {
			if err := remote.CheckUserProject(*s.UserProject); err != nil {
				return false, err
			}
		}
		c.UserProject = *s.UserProject
	}
	return changed, nil
}

// GCSSettingsChanged is RemoteSetGCS's result.
type GCSSettingsChanged struct {
	Config *RemoteConfig
	// Intent is what an endpoint change did with the remote's
	// interrupted push: "published" (its generation was there: Gen) or
	// "discarded"; "" if it had none.
	Intent string
	Gen    int64
}

// RemoteSetGCS changes the endpoint and user project of the GCS remote
// named name, under its lock, checking them locally and sending nothing.
// The remote stays the same bucket and prefix: its receipt, view cache
// and staging folder are kept. Changing the endpoint is refused while a
// pull's journal names the remote, and while it has an interrupted push
// unless s.DiscardIntent, which settles it through the old endpoint
// first: nothing proves the new origin serves the same store.
func (e *Engine) RemoteSetGCS(ctx context.Context, name string, s GCSSettings) (*GCSSettingsChanged, error) {
	unlock, err := e.s.LockRemote(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	c, err := e.Remote(name)
	if err != nil {
		return nil, err
	}
	if c.Kind != RemoteKindGCS {
		return nil, fmt.Errorf("remote %s: %w", name, ErrNotGCSSettings)
	}
	res := &GCSSettingsChanged{Config: c}
	if s.Endpoint == nil && s.UserProject == nil && !s.AllowTokenToEndpoint {
		return res, nil
	}
	if c.lost && (s.Endpoint == nil || s.UserProject == nil) {
		return nil, fmt.Errorf("remote %s: %w", name, ErrRestoreBoth)
	}
	next := *c
	changed, err := s.apply(&next)
	if err != nil {
		return nil, fmt.Errorf("remote %s: %w", name, err)
	}
	// Setting them again settles settings an older version lost.
	next.lost = false
	if c.lost {
		if err := e.checkRestore(ctx, &next, s.DiscardIntent, res); err != nil {
			return nil, err
		}
	} else if changed {
		if j, err := e.readJournal(); err != nil {
			return nil, err
		} else if j != nil && j.Remote == name {
			return nil, fmt.Errorf("remote %s: %w", name, ErrPullPendingHere)
		}
		rec, err := e.readReceipt(name)
		if err != nil {
			return nil, err
		}
		in, err := e.livePushIntent(name, rec)
		if err != nil {
			return nil, err
		}
		if in != nil {
			if !s.DiscardIntent {
				return nil, fmt.Errorf("remote %s: %w", name, ErrPushIntentHere)
			}
			if res.Intent, res.Gen, err = e.settleIntent(ctx, c, rec, in); err != nil {
				return nil, err
			}
		}
	}
	if err := e.saveRemote(&next); err != nil {
		return nil, err
	}
	res.Config = &next
	return res, nil
}

// ErrRestoreUnverified is returned for a restore of lost settings that
// can't show the restored endpoint serves the store this machine read.
var ErrRestoreUnverified = errors.New("the restored settings can't be checked against the store this machine read")

// checkRestore checks the restored settings next of a remote whose
// settings were lost before they are saved: the old endpoint being
// unknown, the store they reach must be the one this machine last read
// (the receipt's generation there, digest for digest), else nothing is
// saved. With no generation read, nothing can show it: unsettled work
// then refuses, a push intent unless discard, which settles it through
// next (recorded if its generation is there byte for byte, else
// removed unpublished: a fresh push uploads it again). With discard, a
// live intent is settled through next once the store is checked.
func (e *Engine) checkRestore(ctx context.Context, next *RemoteConfig, discard bool, res *GCSSettingsChanged) error {
	name := next.Name
	rec, err := e.readReceipt(name)
	if err != nil {
		return err
	}
	in, err := e.livePushIntent(name, rec)
	if err != nil {
		return err
	}
	j, err := e.readJournal()
	if err != nil {
		return err
	}
	journal := j != nil && j.Remote == name
	read, _ := rec.readTo()
	switch {
	case read > 0:
		r, err := e.openRemote(ctx, next)
		if err != nil {
			return err
		}
		if _, err := e.loadView(ctx, name, r, rec); errors.Is(err, ErrRemoteChanged) {
			return fmt.Errorf("remote %s: %w: generation %d at %s isn't the one this machine read; nothing was saved: restore the endpoint it was reached through", name, ErrRemoteChanged, read, gcsEndpointName(next))
		} else if err != nil {
			return err
		}
	case journal:
		return fmt.Errorf("remote %s: %w (an interrupted pull, no generation read)", name, ErrRestoreUnverified)
	case in != nil && !discard:
		return fmt.Errorf("remote %s: %w (an interrupted push, no generation read): pass --discard-intent to settle it through the restored endpoint, recorded if its generation is there, else dropped unpublished", name, ErrRestoreUnverified)
	}
	if in != nil && discard {
		if res.Intent, res.Gen, err = e.settleIntent(ctx, next, rec, in); err != nil {
			return err
		}
	}
	return nil
}

// gcsEndpointName is the endpoint the GCS remote c is reached through.
func gcsEndpointName(c *RemoteConfig) string {
	if c.Endpoint == "" {
		return remote.GCSEndpoint
	}
	return c.Endpoint
}

// requesterPaysAdvice returns how to bill a requester-pays bucket (the
// command, how) when err is GCS saying one was read without a user
// project, else "".
func requesterPaysAdvice(how string, err error) string {
	var ge *remote.GCSError
	if errors.As(err, &ge) && ge.Status == http.StatusBadRequest &&
		(ge.Reason == "userProjectMissing" || strings.Contains(strings.ToLower(ge.Message), "requester pays")) {
		return "; name the project to bill with " + how
	}
	return ""
}
