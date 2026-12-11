package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
