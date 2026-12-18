package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestUploadScrub: a session's URI and upload ID never reach an error's
// text, and the cause stays reachable.
func TestUploadScrub(t *testing.T) {
	uri := "https://storage.googleapis.com/upload/storage/v1/b/b/o?uploadType=resumable&upload_id=SECRET123"
	u := &upload{name: "k", uri: uri, uploadID: "SECRET123"}
	err := u.scrub(&url.Error{Op: "Put", URL: uri, Err: context.DeadlineExceeded})
	if strings.Contains(err.Error(), "SECRET123") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("scrubbed: %v", err)
	}
	cause := errors.New("connection to " + uri + " reset (upload SECRET123)")
	err = u.scrub(&url.Error{Op: "Put", URL: uri, Err: cause})
	if strings.Contains(err.Error(), "SECRET123") || !errors.Is(err, cause) {
		t.Fatalf("scrubbed: %v", err)
	}
	if got := u.scrubText("Invalid upload_id SECRET123"); got != "Invalid upload_id <session>" {
		t.Fatalf("message: %q", got)
	}
}

// TestAnswerErrorScrubbedBeforeCut: a session echoed across the point
// where a message is shortened is still left out.
func TestAnswerErrorScrubbedBeforeCut(t *testing.T) {
	uri := "https://storage.googleapis.com/upload/storage/v1/b/b/o?uploadType=resumable&upload_id=SECRET123"
	u := &upload{name: "k", uri: uri, uploadID: "SECRET123"}
	// The cut at 300 bytes falls inside the upload ID.
	msg := strings.Repeat("x", 300-len("SECRET")/2-strings.Index(uri, "SECRET")-1) + " " + uri
	body, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg}})
	resp := &http.Response{StatusCode: 400, Body: io.NopCloser(bytes.NewReader(body))}
	err := u.answerError(resp)
	if strings.Contains(err.Error(), "SEC") || !strings.Contains(err.Error(), "<session>") {
		t.Fatalf("answer error: %v", err)
	}
}

// TestTransientImpersonationRefusal: IAM Credentials' 4xx refusal of an
// impersonation, a plain error that says its status, isn't retried; a
// 5xx is.
func TestTransientImpersonationRefusal(t *testing.T) {
	for status, want := range map[string]bool{"403": false, "400": false, "429": true, "408": true, "503": true} {
		err := &TokenError{Path: "/c.json", err: fmt.Errorf("oauth2: cannot fetch token: oauth2/google: status code %s: denied", status)}
		if got := transientErr(fmt.Errorf("listing: %w", err)); got != want {
			t.Errorf("status %s: transient %v, want %v", status, got, want)
		}
	}
	// A source token's failure quoted in the impersonation's error is
	// the source's: its text can't make it a refusal.
	quoted := &TokenError{Path: "/c.json", err: errors.New("oauth2/google: unable to generate access token: 503: body says status code 403: x")}
	if !transientErr(quoted) {
		t.Error("a quoted status was read as the impersonation's")
	}
	if !transientErr(&TokenError{Path: "/c.json", err: errors.New("connection reset")}) {
		t.Error("a failure without a status isn't retried")
	}
}
