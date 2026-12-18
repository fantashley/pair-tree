package remote

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// statusResumeIncomplete is a session's answer while the upload isn't
// finished: its Range header says which bytes GCS has persisted.
const statusResumeIncomplete = 308

// putResumable sends a spooled object through a resumable upload session:
// started under ifGenerationMatch=0, sent in chunks from the offset GCS
// confirms, and settled through the session's status query when an
// answer is lost. See docs/DESIGN.md, "GCS backend", Resumable uploads.
func (g *GCS) putResumable(ctx context.Context, name string, sp *spooled, id string, meta []byte) (bool, error) {
	rt := retrier{p: g.retry}
	uri, done, created, err := g.startSession(ctx, name, sp, meta, id, &rt)
	if err != nil || done {
		return created, err
	}
	u := &upload{g: g, name: name, id: id, sp: sp, uri: uri}
	if p, err := url.Parse(uri); err == nil {
		u.uploadID = p.Query().Get("upload_id")
	}
	return u.run(ctx, &rt)
}

// startSession starts the upload session, returning its URI, or done
// with the call's outcome when the start already settles it (the name is
// taken).
func (g *GCS) startSession(ctx context.Context, name string, sp *spooled, meta []byte, id string, rt *retrier) (uri string, done, created bool, err error) {
	u := g.uploadURL(url.Values{"uploadType": {"resumable"}, "ifGenerationMatch": {"0"}, "fields": {"name,metadata"}})
	newReq := func(actx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(actx, http.MethodPost, u, bytes.NewReader(meta))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
		req.Header.Set("X-Upload-Content-Type", "application/octet-stream")
		req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(sp.size, 10))
		return req, nil
	}
	var last error
	for {
		resp, cancel, err := g.attempt(ctx, g.retry.Attempt, newReq)
		if err != nil {
			if ctx.Err() != nil {
				return "", true, false, ctx.Err()
			}
			if !transientErr(err) {
				return "", true, false, fmt.Errorf("gcs put %s: %w", name, err)
			}
			last = err
		} else {
			status := resp.StatusCode
			switch {
			case status >= 200 && status < 300:
				loc := resp.Header.Get("Location")
				drain(resp)
				cancel()
				if err := g.checkSession(loc); err != nil {
					return "", true, false, fmt.Errorf("gcs put %s: %w", name, err)
				}
				return loc, false, false, nil
			case status == http.StatusPreconditionFailed:
				// Starting a session creates nothing, so no attempt of this
				// call can have made the object there.
				drain(resp)
				cancel()
				return "", true, false, nil
			case status == http.StatusForbidden:
				gerr := answerError("put", name, resp)
				cancel()
				c, err := g.forbidden(ctx, name, id, gerr)
				return "", true, c, err
			case retryableStatus(status):
				last = answerError("put", name, resp)
				cancel()
			default:
				gerr := answerError("put", name, resp)
				cancel()
				return "", true, false, gerr
			}
		}
		more, err := rt.next(ctx)
		if err != nil {
			return "", true, false, err
		}
		if !more {
			return "", true, false, fmt.Errorf("gcs put %s: giving up after %d attempts: %w", name, rt.n, last)
		}
	}
}

// checkSession refuses a session URI that isn't an absolute URL on the
// endpoint's origin (scheme, host and port), or that has user
// information or a fragment, so the token is never sent elsewhere. Its
// errors never carry the URI, nor its host.
func (g *GCS) checkSession(loc string) error {
	if loc == "" {
		return errors.New("the upload session's start answered without its location")
	}
	got, err := url.Parse(loc)
	if err != nil || !got.IsAbs() || got.Opaque != "" || got.User != nil ||
		got.Fragment != "" || got.RawFragment != "" || strings.Contains(loc, "#") {
		return errors.New("the upload session's location isn't a plain absolute URL")
	}
	if !sameOrigin(got, g.origin) {
		return fmt.Errorf("the upload session's location isn't on the endpoint %s", g.endpoint)
	}
	return nil
}

// upload is one resumable session's progress.
type upload struct {
	g        *GCS
	name, id string
	sp       *spooled
	uri      string // the session: never in an error
	uploadID string
	off      int64 // the bytes GCS confirmed persisted
	sent     int64 // the end of the bytes sent so far
	query    bool  // the next step asks the session where it is
}

// step is the outcome of one request: done with the call's result, or
// failed (wait, then go on), or neither (go on at once).
type step struct {
	done    bool
	created bool
	err     error
	failed  error
}

func finished(created bool, err error) step { return step{done: true, created: created, err: err} }
func failed(err error) step                 { return step{failed: err} }

func (u *upload) run(ctx context.Context, rt *retrier) (bool, error) {
	mark := u.off
	for {
		var s step
		if u.query || u.off == u.sp.size {
			s = u.ask(ctx)
		} else {
			s = u.send(ctx)
		}
		if s.done {
			return s.created, s.err
		}
		if s.failed == nil {
			continue
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		// Progress since the previous failure starts the retries over.
		if u.off > mark {
			rt.reset()
		}
		mark = u.off
		more, err := rt.next(ctx)
		if err != nil {
			return false, err
		}
		if !more {
			return false, fmt.Errorf("gcs put %s: giving up after %d attempts: %w", u.name, rt.n, s.failed)
		}
	}
}

// send sends the next chunk from the confirmed offset.
func (u *upload) send(ctx context.Context) step {
	g, size, off := u.g, u.sp.size, u.off
	n := min(g.resumable.Chunk, size-off)
	last := off+n == size
	body := func() io.ReadCloser { return io.NopCloser(io.NewSectionReader(u.sp.f, off, n)) }
	newReq := func(actx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(actx, http.MethodPut, u.uri, body())
		if err != nil {
			return nil, err
		}
		req.GetBody = func() (io.ReadCloser, error) { return body(), nil }
		req.ContentLength = n
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, off+n-1, size))
		if last {
			req.Header.Set("X-Goog-Hash", "crc32c="+crcString(u.sp.crc32c)+",md5="+base64.StdEncoding.EncodeToString(u.sp.md5))
		}
		return req, nil
	}
	u.sent = max(u.sent, off+n)
	timeout := g.retry.Attempt + time.Duration(n>>20)*g.retry.PerMiB
	resp, cancel, err := g.attempt(ctx, timeout, newReq)
	if err != nil {
		return u.lost(ctx, err)
	}
	return u.answer(ctx, resp, cancel)
}

// ask sends the session's status query.
func (u *upload) ask(ctx context.Context) step {
	newReq := func(actx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(actx, http.MethodPut, u.uri, http.NoBody)
		if err != nil {
			return nil, err
		}
		req.ContentLength = 0
		req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", u.sp.size))
		return req, nil
	}
	resp, cancel, err := u.g.attempt(ctx, u.g.retry.Attempt, newReq)
	if err != nil {
		return u.lost(ctx, err)
	}
	return u.answer(ctx, resp, cancel)
}

// lost handles a request that got no answer: the session is asked next.
func (u *upload) lost(ctx context.Context, err error) step {
	if ctx.Err() != nil {
		return finished(false, ctx.Err())
	}
	err = u.scrub(err)
	if !transientErr(err) {
		return finished(false, fmt.Errorf("gcs put %s: %w", u.name, err))
	}
	u.query = true
	return failed(err)
}

// answer handles a chunk's or a status query's answer.
func (u *upload) answer(ctx context.Context, resp *http.Response, cancel context.CancelFunc) step {
	defer cancel()
	switch status := resp.StatusCode; {
	case status == http.StatusOK || status == http.StatusCreated:
		return u.done(ctx, resp)
	case status == statusResumeIncomplete:
		rng := resp.Header.Get("Range")
		drain(resp)
		return u.confirmed(rng)
	case status == http.StatusPreconditionFailed:
		drain(resp)
		return finished(u.g.ownObject(ctx, u.name, u.id))
	case status == http.StatusForbidden:
		gerr := u.answerError(resp)
		return finished(u.g.forbidden(ctx, u.name, u.id, gerr))
	case status == http.StatusNotFound || status == http.StatusGone:
		drain(resp)
		return finished(u.gone(ctx))
	case retryableStatus(status):
		gerr := u.answerError(resp)
		u.query = true
		return failed(gerr)
	default:
		return finished(false, u.answerError(resp))
	}
}

// done reads a finished upload's object resource: created true if its
// put ID is this call's. A body that can't be read whole is a lost
// answer: the session is asked again.
func (u *upload) done(ctx context.Context, resp *http.Response) step {
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	var m objectMeta
	if err == nil {
		err = json.Unmarshal(data, &m)
	}
	if err != nil {
		return u.lost(ctx, fmt.Errorf("reading the finished upload's answer: %w", err))
	}
	if m.Metadata[gcsPutID] != u.id {
		return finished(false, fmt.Errorf("gcs put %s: the session finished with an object that isn't this call's", u.name))
	}
	return finished(true, nil)
}

// errNoProgress is a 308 that confirmed no new byte.
var errNoProgress = errors.New("the upload session confirmed no new bytes")

// errUnsettled is a 308 confirming every byte of an unfinished upload.
var errUnsettled = errors.New("the upload session holds every byte but hasn't finished")

// confirmed takes a 308's Range header: the persisted bytes are 0 to N.
func (u *upload) confirmed(rng string) step {
	var next int64
	if rng != "" {
		end, ok := strings.CutPrefix(rng, "bytes=0-")
		v, err := strconv.ParseInt(end, 10, 64)
		if !ok || err != nil || v < 0 || strconv.FormatInt(v, 10) != end {
			return finished(false, fmt.Errorf("gcs put %s: the upload session answered with a malformed range", u.name))
		}
		next = v + 1
	}
	switch {
	case next < u.off:
		return finished(false, fmt.Errorf("gcs put %s: the upload session went back from %d persisted bytes to %d", u.name, u.off, next))
	case next > u.sent:
		return finished(false, fmt.Errorf("gcs put %s: the upload session reports %d bytes persisted, past the %d sent", u.name, next, u.sent))
	}
	progress := next > u.off
	// A status query's answer that nothing more was kept isn't a
	// failure of its own: the failure that led to the query was counted
	// already, and the next request sends the chunk again.
	asked := u.query
	u.off = next
	u.query = false
	switch {
	case u.off == u.sp.size:
		u.query = true
		return failed(errUnsettled)
	case !progress && !asked:
		return failed(errNoProgress)
	}
	return step{}
}

// gone settles a call whose session no longer exists: created true only
// if the object there is this call's, since a final chunk may have
// committed before the session went; anything else is an error, so a
// push keeps its intent.
func (u *upload) gone(ctx context.Context) (bool, error) {
	got, ok, err := u.g.putID(ctx, u.name)
	switch {
	case err != nil:
		return false, fmt.Errorf("gcs put %s: the upload session is gone, and reading the object failed: %w", u.name, err)
	case !ok:
		return false, fmt.Errorf("gcs put %s: the upload session is gone and no object is there", u.name)
	case got != u.id:
		return false, fmt.Errorf("gcs put %s: the upload session is gone and the object there isn't this call's", u.name)
	}
	return true, nil
}

// answerError is answerError with the session left out of its message.
func (u *upload) answerError(resp *http.Response) error {
	return answerErrorScrubbed("put", u.name, resp, u.scrubText)
}

// scrubText replaces the session URI and its upload ID in s.
func (u *upload) scrubText(s string) string {
	s = strings.ReplaceAll(s, u.uri, "<session>")
	if u.uploadID != "" {
		s = strings.ReplaceAll(s, u.uploadID, "<session>")
	}
	return s
}

// scrub drops a transport error's URL and the session from its text,
// keeping the cause for errors.Is and errors.As.
func (u *upload) scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	msg := err.Error()
	if clean := u.scrubText(msg); clean != msg {
		return &scrubbed{msg: clean, err: err}
	}
	return err
}

type scrubbed struct {
	msg string
	err error
}

func (e *scrubbed) Error() string { return e.msg }
func (e *scrubbed) Unwrap() error { return e.err }
