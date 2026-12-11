package remote

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// GCS is a Remote in a Google Cloud Storage bucket, optionally under a
// prefix, through the JSON API. See docs/DESIGN.md, "GCS backend".
//
// Key K is object PREFIX/K. Uploads carry ifGenerationMatch=0, so GCS
// creates an object only if its name is free; they are spooled to a
// private temporary file first and sent as one multipart request with
// the bytes' CRC32C and MD5 and a random per-call ID in custom metadata,
// which tells a lost answer's own object from another writer's.
// Transient failures are retried with backoff. GCS acknowledges a write
// only once it is stored redundantly, and reads and lists are strongly
// consistent, so whatever a call reports is durable. A GCS is safe for
// concurrent use: each call keeps its own put ID and retry state.
type GCS struct {
	bucket   string
	prefix   string
	endpoint string
	client   *http.Client
	retry    GCSRetry
}

// GCSEndpoint is the JSON API's endpoint.
const GCSEndpoint = "https://storage.googleapis.com"

// GCSScope is the OAuth scope the backend asks for.
const GCSScope = "https://www.googleapis.com/auth/devstorage.read_write"

// gcsPutID is the custom metadata key holding an upload's per-call ID.
const gcsPutID = "pairtree-put"

// gcsIdleConns is how many idle connections to the endpoint are kept:
// enough for the transfers a push or pull runs at once.
const gcsIdleConns = 64

// gcsMaxName is GCS's limit on an object name, in bytes.
const gcsMaxName = 1024

// GCSMaxPrefix bounds a prefix, so every PairDB key fits below it within
// GCS's limits on a name (1024 bytes; 512 for a hierarchical namespace's
// folder path).
const GCSMaxPrefix = 256

// checkGCSPrefix checks a prefix: empty, or a valid key of at most
// GCSMaxPrefix bytes.
func checkGCSPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	if err := CheckKey(prefix); err != nil {
		return fmt.Errorf("prefix: %w", err)
	}
	if len(prefix) > GCSMaxPrefix {
		return fmt.Errorf("prefix %q is over %d bytes", prefix, GCSMaxPrefix)
	}
	return nil
}

// GCSRetry is the retry policy. Zero fields take the defaults.
type GCSRetry struct {
	// Initial is the first backoff's ceiling; each later one doubles,
	// up to Max. A wait is a random duration below the ceiling.
	Initial, Max time.Duration
	// Attempts bounds the attempts of one call (the first included).
	Attempts int
	// Budget bounds the time one call spends waiting between attempts.
	Budget time.Duration
	// Attempt is one attempt's timeout, plus PerMiB for each MiB an
	// upload sends. A download's timeout is for the response to start,
	// then for each read of its body.
	Attempt, PerMiB time.Duration
}

// DefaultGCSRetry is the policy used for zero fields.
var DefaultGCSRetry = GCSRetry{
	Initial:  250 * time.Millisecond,
	Max:      16 * time.Second,
	Attempts: 8,
	Budget:   2 * time.Minute,
	Attempt:  60 * time.Second,
	PerMiB:   time.Second,
}

func (r GCSRetry) withDefaults() GCSRetry {
	d := DefaultGCSRetry
	if r.Initial > 0 {
		d.Initial = r.Initial
	}
	if r.Max > 0 {
		d.Max = r.Max
	}
	if r.Attempts > 0 {
		d.Attempts = r.Attempts
	}
	if r.Budget > 0 {
		d.Budget = r.Budget
	}
	if r.Attempt > 0 {
		d.Attempt = r.Attempt
	}
	if r.PerMiB > 0 {
		d.PerMiB = r.PerMiB
	}
	return d
}

// GCSOptions configures OpenGCS.
type GCSOptions struct {
	Bucket string
	Prefix string // "" or a valid key
	// Client sends the requests, authenticated. Nil uses
	// CredentialsFile, else finds Application Default Credentials.
	Client *http.Client
	// CredentialsFile, if set, is an absolute path to the remote's own
	// credentials file, read and checked by ReadCredentialsFile. A
	// failure is an error: it never falls back to Application Default
	// Credentials.
	CredentialsFile string
	// Endpoint replaces GCSEndpoint (tests).
	Endpoint string
	Retry    GCSRetry
}

// ErrNoCredentials wraps the error OpenGCS returns when no Application
// Default Credentials are found.
var ErrNoCredentials = errors.New("no Google credentials found: run gcloud auth application-default login, set GOOGLE_APPLICATION_CREDENTIALS to a credentials file, or give the remote its own (pair-tree remote credentials NAME --file FILE)")

// OpenGCS returns the GCS remote for opts. It checks the names and finds
// credentials; it sends no request.
func OpenGCS(ctx context.Context, opts GCSOptions) (*GCS, error) {
	if err := CheckBucket(opts.Bucket); err != nil {
		return nil, err
	}
	if err := checkGCSPrefix(opts.Prefix); err != nil {
		return nil, err
	}
	g := &GCS{
		bucket:   opts.Bucket,
		prefix:   opts.Prefix,
		endpoint: strings.TrimSuffix(opts.Endpoint, "/"),
		client:   opts.Client,
		retry:    opts.Retry.withDefaults(),
	}
	if g.endpoint == "" {
		g.endpoint = GCSEndpoint
	}
	if g.client == nil {
		// Token requests are made outside any attempt's context, so they
		// get their own timeout: their client is the one the context
		// given to FindDefaultCredentials carries. That context outlives
		// ctx, since tokens are refreshed later.
		tctx := context.WithValue(context.Background(), oauth2.HTTPClient, &http.Client{Timeout: g.retry.Attempt})
		var creds *google.Credentials
		if opts.CredentialsFile != "" {
			c, err := credentialsFromFile(tctx, opts.CredentialsFile)
			if err != nil {
				return nil, err
			}
			creds = c
		} else {
			c, err := google.FindDefaultCredentials(tctx, GCSScope)
			if err != nil {
				return nil, fmt.Errorf("%w (%v)", ErrNoCredentials, err)
			}
			creds = c
		}
		// A push or pull sends many requests at once (DefaultRemoteJobs
		// in the engine): keep that many connections for reuse.
		base := http.DefaultTransport
		if t, ok := base.(*http.Transport); ok {
			t = t.Clone()
			t.MaxIdleConnsPerHost = gcsIdleConns
			base = t
		}
		g.client = &http.Client{Transport: &tokenTransport{
			src:  oauth2.ReuseTokenSource(nil, creds.TokenSource),
			base: base,
		}}
	}
	return g, nil
}

// tokenTransport authorizes each request with a token from src. A token
// request runs apart from the request's context (TokenSource takes
// none), so the request stops waiting for it once its context ends; the
// token request itself ends by its own timeout.
type tokenTransport struct {
	src  oauth2.TokenSource
	base http.RoundTripper
}

func (t *tokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	type answer struct {
		tok *oauth2.Token
		err error
	}
	ch := make(chan answer, 1)
	go func() {
		tok, err := t.src.Token()
		ch <- answer{tok, err}
	}()
	fail := func(err error) (*http.Response, error) {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	select {
	case <-req.Context().Done():
		return fail(req.Context().Err())
	case a := <-ch:
		if a.err != nil {
			return fail(a.err)
		}
		r := req.Clone(req.Context())
		a.tok.SetAuthHeader(r)
		return t.base.RoundTrip(r)
	}
}

// CheckBucket returns an error unless name is a valid GCS bucket name:
// 3 to 63 characters of lowercase letters, digits, '-', '_' and '.',
// starting and ending with a letter or digit; with dots, up to 222, each
// dot-separated part at most 63.
func CheckBucket(name string) error {
	bad := func(why string) error { return fmt.Errorf("invalid bucket name %q: %s", name, why) }
	max := 63
	if strings.Contains(name, ".") {
		max = 222
	}
	if len(name) < 3 || len(name) > max {
		return bad(fmt.Sprintf("it must have 3 to %d characters", max))
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return bad("only lowercase letters, digits, '-', '_' and '.' are allowed")
		}
	}
	alnum := func(c byte) bool { return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' }
	if !alnum(name[0]) || !alnum(name[len(name)-1]) {
		return bad("it must start and end with a letter or digit")
	}
	for _, part := range strings.Split(name, ".") {
		if part == "" || len(part) > 63 {
			return bad("each dot-separated part must have 1 to 63 characters")
		}
	}
	return nil
}

// ParseGCSURL splits gs://BUCKET[/PREFIX] and checks both.
func ParseGCSURL(s string) (bucket, prefix string, err error) {
	rest, ok := strings.CutPrefix(s, "gs://")
	if !ok {
		return "", "", fmt.Errorf("%q isn't a gs://BUCKET[/PREFIX] URL", s)
	}
	bucket, prefix, _ = strings.Cut(rest, "/")
	// One trailing slash is allowed (gs://b/, gs://b/p/); gs://b// isn't.
	if p, ok := strings.CutSuffix(prefix, "/"); ok {
		if p == "" {
			return "", "", fmt.Errorf("%q has an empty prefix", s)
		}
		prefix = p
	}
	if err := CheckBucket(bucket); err != nil {
		return "", "", err
	}
	if err := checkGCSPrefix(prefix); err != nil {
		return "", "", fmt.Errorf("%s: %w", s, err)
	}
	return bucket, prefix, nil
}

// GCSURL formats gs://BUCKET[/PREFIX].
func GCSURL(bucket, prefix string) string {
	if prefix == "" {
		return "gs://" + bucket
	}
	return "gs://" + bucket + "/" + prefix
}

// URL returns the remote's gs:// URL.
func (g *GCS) URL() string { return GCSURL(g.bucket, g.prefix) }

// name returns key's object name, checking key.
func (g *GCS) name(key string) (string, error) {
	if err := CheckKey(key); err != nil {
		return "", err
	}
	n := key
	if g.prefix != "" {
		n = g.prefix + "/" + key
	}
	if len(n) > gcsMaxName {
		return "", fmt.Errorf("%w: %q makes an object name over %d bytes", ErrBadKey, key, gcsMaxName)
	}
	return n, nil
}

// root is the object name prefix every key is under.
func (g *GCS) root() string {
	if g.prefix == "" {
		return ""
	}
	return g.prefix + "/"
}

func (g *GCS) objectURL(name string, q url.Values) string {
	return g.endpoint + "/storage/v1/b/" + url.PathEscape(g.bucket) + "/o/" + url.PathEscape(name) + "?" + q.Encode()
}

// GCSError is an HTTP error answer.
type GCSError struct {
	Op      string
	Object  string
	Status  int
	Message string
}

func (e *GCSError) Error() string {
	what := e.Op
	if e.Object != "" {
		what += " " + e.Object
	}
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("gcs %s: %d %s", what, e.Status, msg)
}

// answerError reads an error answer's message and closes its body.
func answerError(op, object string, resp *http.Response) *GCSError {
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &e) == nil && e.Error.Message != "" {
		msg = e.Error.Message
	}
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return &GCSError{Op: op, Object: object, Status: resp.StatusCode, Message: msg}
}

func drain(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

// retryableStatus reports whether an answer with status is transient.
func retryableStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// transientErr reports whether a transport error is worth retrying:
// anything but a token request the token endpoint refused.
func transientErr(err error) bool {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) && re.Response != nil && re.Response.StatusCode < 500 {
		return false
	}
	return true
}

// retrier counts one call's attempts and waits between them.
type retrier struct {
	p      GCSRetry
	n      int
	waited time.Duration
}

// next waits before another attempt, or returns false when the policy
// allows none. It returns ctx's error if ctx ends while it waits.
func (r *retrier) next(ctx context.Context) (bool, error) {
	r.n++
	if r.n >= r.p.Attempts {
		return false, nil
	}
	ceil := r.p.Initial << (r.n - 1)
	if ceil > r.p.Max || ceil <= 0 {
		ceil = r.p.Max
	}
	d := time.Duration(0)
	if ceil > 0 {
		if v, err := rand.Int(rand.Reader, big.NewInt(int64(ceil))); err == nil {
			d = time.Duration(v.Int64())
		}
	}
	if r.waited+d > r.p.Budget {
		return false, nil
	}
	r.waited += d
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-t.C:
		return true, nil
	}
}

// attempt sends one request with a timeout. The returned cancel ends
// the attempt's context; the caller calls it once done with the body.
func (g *GCS) attempt(ctx context.Context, timeout time.Duration, newReq func(context.Context) (*http.Request, error)) (*http.Response, context.CancelFunc, error) {
	actx, cancel := context.WithTimeout(ctx, timeout)
	req, err := newReq(actx)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	resp, err := g.client.Do(req)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return resp, cancel, nil
}

// spooled is an upload's bytes in a private temporary file.
type spooled struct {
	f      *os.File
	size   int64
	crc32c uint32
	md5    []byte
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// spool copies r into a temporary file (0600, removed by close), with
// its checksums.
func spool(ctx context.Context, r io.Reader) (*spooled, error) {
	f, err := os.CreateTemp("", "pair-tree-put-*")
	if err != nil {
		return nil, err
	}
	os.Remove(f.Name()) // the open descriptor keeps it until closed
	c := crc32.New(castagnoli)
	m := md5.New()
	n, err := io.Copy(io.MultiWriter(f, c, m), ctxReader{ctx, r})
	if err != nil {
		f.Close()
		return nil, err
	}
	return &spooled{f: f, size: n, crc32c: c.Sum32(), md5: m.Sum(nil)}, nil
}

func (s *spooled) close() { s.f.Close() }

func crcString(v uint32) string {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return base64.StdEncoding.EncodeToString(b[:])
}

func newPutID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// PutIfAbsent implements Remote.
func (g *GCS) PutIfAbsent(ctx context.Context, key string, r io.Reader) (bool, error) {
	name, err := g.name(key)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	sp, err := spool(ctx, r)
	if err != nil {
		return false, fmt.Errorf("object %s: %w", key, err)
	}
	defer sp.close()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	id, err := newPutID()
	if err != nil {
		return false, err
	}
	meta, err := json.Marshal(map[string]any{
		"name":        name,
		"contentType": "application/octet-stream",
		"crc32c":      crcString(sp.crc32c),
		"md5Hash":     base64.StdEncoding.EncodeToString(sp.md5),
		"metadata":    map[string]string{gcsPutID: id},
	})
	if err != nil {
		return false, err
	}
	boundary, err := newPutID()
	if err != nil {
		return false, err
	}
	head := "--" + boundary + "\r\nContent-Type: application/json; charset=UTF-8\r\n\r\n" + string(meta) +
		"\r\n--" + boundary + "\r\nContent-Type: application/octet-stream\r\n\r\n"
	tail := "\r\n--" + boundary + "--\r\n"
	q := url.Values{"uploadType": {"multipart"}, "ifGenerationMatch": {"0"}, "fields": {"name"}}
	u := g.endpoint + "/upload/storage/v1/b/" + url.PathEscape(g.bucket) + "/o?" + q.Encode()
	body := func() io.ReadCloser {
		return io.NopCloser(io.MultiReader(strings.NewReader(head), io.NewSectionReader(sp.f, 0, sp.size), strings.NewReader(tail)))
	}
	newReq := func(actx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(actx, http.MethodPost, u, body())
		if err != nil {
			return nil, err
		}
		// The transport may resend the body itself (a connection
		// closed before the request went out).
		req.GetBody = func() (io.ReadCloser, error) { return body(), nil }
		req.ContentLength = int64(len(head)) + sp.size + int64(len(tail))
		req.Header.Set("Content-Type", "multipart/related; boundary="+boundary)
		return req, nil
	}
	timeout := g.retry.Attempt + time.Duration(sp.size>>20)*g.retry.PerMiB
	rt := retrier{p: g.retry}
	// unknown is set once an attempt may have created the object without
	// our hearing so.
	unknown := false
	var last error
	for {
		resp, cancel, err := g.attempt(ctx, timeout, newReq)
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if !transientErr(err) {
				return false, fmt.Errorf("gcs put %s: %w", name, err)
			}
			unknown = true
			last = err
		} else {
			status := resp.StatusCode
			switch {
			case status >= 200 && status < 300:
				drain(resp)
				cancel()
				return true, nil
			case status == http.StatusPreconditionFailed:
				drain(resp)
				cancel()
				if !unknown {
					return false, nil
				}
				return g.ownObject(ctx, name, id)
			case status == http.StatusForbidden:
				gerr := answerError("put", name, resp)
				cancel()
				// A principal that may create but not delete can be told
				// 403 for a name that exists: only an object there makes
				// it an answer.
				got, ok, err := g.putID(ctx, name)
				if err != nil {
					return false, fmt.Errorf("%w (and reading the object: %v)", gerr, err)
				}
				if !ok {
					return false, gerr
				}
				return got == id, nil
			case retryableStatus(status):
				gerr := answerError("put", name, resp)
				cancel()
				if status >= 500 {
					unknown = true
				}
				last = gerr
			default:
				gerr := answerError("put", name, resp)
				cancel()
				return false, gerr
			}
		}
		more, err := rt.next(ctx)
		if err != nil {
			return false, err
		}
		if !more {
			return false, fmt.Errorf("gcs put %s: giving up after %d attempts: %w", name, rt.n, last)
		}
	}
}

// ownObject decides, after an attempt whose answer was lost, whether the
// object at name is this call's: created true if its put ID is id.
func (g *GCS) ownObject(ctx context.Context, name, id string) (bool, error) {
	got, ok, err := g.putID(ctx, name)
	if err != nil {
		return false, fmt.Errorf("gcs put %s: the name is taken, and reading whose object it is failed: %w", name, err)
	}
	if !ok {
		// Precondition failed but nothing is there: the remote never
		// removes objects, so this isn't an answer we can trust.
		return false, fmt.Errorf("gcs put %s: the name was reported taken, but no object is there", name)
	}
	return got == id, nil
}

// objectMeta is the part of an object's metadata the backend reads.
type objectMeta struct {
	Name     string            `json:"name"`
	Metadata map[string]string `json:"metadata"`
}

// stat reads name's metadata: ok false if there is no such object.
func (g *GCS) stat(ctx context.Context, name string) (*objectMeta, bool, error) {
	u := g.objectURL(name, url.Values{"fields": {"name,metadata"}})
	rt := retrier{p: g.retry}
	var last error
	for {
		resp, cancel, err := g.attempt(ctx, g.retry.Attempt, func(actx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(actx, http.MethodGet, u, nil)
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			if !transientErr(err) {
				return nil, false, fmt.Errorf("gcs stat %s: %w", name, err)
			}
			last = err
		} else {
			switch {
			case resp.StatusCode == http.StatusOK:
				var m objectMeta
				err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m)
				drain(resp)
				cancel()
				if err != nil {
					last = fmt.Errorf("gcs stat %s: %w", name, err)
					break
				}
				return &m, true, nil
			case resp.StatusCode == http.StatusNotFound:
				drain(resp)
				cancel()
				return nil, false, nil
			case retryableStatus(resp.StatusCode):
				last = answerError("stat", name, resp)
				cancel()
			default:
				gerr := answerError("stat", name, resp)
				cancel()
				return nil, false, gerr
			}
		}
		more, err := rt.next(ctx)
		if err != nil {
			return nil, false, err
		}
		if !more {
			return nil, false, fmt.Errorf("gcs stat %s: giving up after %d attempts: %w", name, rt.n, last)
		}
	}
}

// putID returns the put ID of the object at name (ok false if none).
func (g *GCS) putID(ctx context.Context, name string) (string, bool, error) {
	m, ok, err := g.stat(ctx, name)
	if err != nil || !ok {
		return "", ok, err
	}
	return m.Metadata[gcsPutID], true, nil
}

// Exists implements Remote.
func (g *GCS) Exists(ctx context.Context, key string) (bool, error) {
	name, err := g.name(key)
	if err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, ok, err := g.stat(ctx, name)
	return ok, err
}

// Get implements Remote.
func (g *GCS) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	name, err := g.name(key)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	u := g.objectURL(name, url.Values{"alt": {"media"}})
	rt := retrier{p: g.retry}
	var last error
	for {
		resp, w, err := g.getAttempt(ctx, u)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !transientErr(err) {
				return nil, fmt.Errorf("gcs get %s: %w", name, err)
			}
			last = err
		} else {
			switch {
			case resp.StatusCode == http.StatusOK:
				return newGetBody(resp, w, name), nil
			}
			// An error answer's body is read under the watchdog too.
			w.arm()
			switch {
			case resp.StatusCode == http.StatusNotFound:
				drain(resp)
				w.stop()
				return nil, fmt.Errorf("%s: %w", key, ErrNotFound)
			case retryableStatus(resp.StatusCode):
				last = answerError("get", name, resp)
				w.stop()
			default:
				gerr := answerError("get", name, resp)
				w.stop()
				return nil, gerr
			}
		}
		more, err := rt.next(ctx)
		if err != nil {
			return nil, err
		}
		if !more {
			return nil, fmt.Errorf("gcs get %s: giving up after %d attempts: %w", name, rt.n, last)
		}
	}
}

// watchdog cancels a download whose response doesn't start, or whose
// body read doesn't return, within its timeout. It runs only while armed
// (waiting for the answer, or inside a Read), never while the caller
// holds the body without reading, and a timer from an earlier arming
// can't cancel a later one.
type watchdog struct {
	mu      sync.Mutex
	timeout time.Duration
	cancel  context.CancelFunc
	t       *time.Timer
	gen     int
	armed   bool
}

func (w *watchdog) arm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.gen++
	gen := w.gen
	w.armed = true
	w.t = time.AfterFunc(w.timeout, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.armed && w.gen == gen {
			w.cancel()
		}
	})
}

func (w *watchdog) disarm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.armed = false
	if w.t != nil {
		w.t.Stop()
	}
}

// stop disarms it and ends the attempt.
func (w *watchdog) stop() {
	w.disarm()
	w.cancel()
}

func (g *GCS) getAttempt(ctx context.Context, u string) (*http.Response, *watchdog, error) {
	actx, cancel := context.WithCancel(ctx)
	w := &watchdog{timeout: g.retry.Attempt, cancel: cancel}
	req, err := http.NewRequestWithContext(actx, http.MethodGet, u, nil)
	if err != nil {
		w.stop()
		return nil, nil, err
	}
	// The stored bytes, never a transcoded form.
	req.Header.Set("Accept-Encoding", "identity")
	w.arm()
	resp, err := g.client.Do(req)
	w.disarm()
	if err != nil {
		w.stop()
		return nil, nil, err
	}
	return resp, w, nil
}

// getBody streams an object, checking its CRC32C at the end: an answer
// without one is an error, since nothing else checks a body.
type getBody struct {
	resp *http.Response
	w    *watchdog
	name string
	crc  hash.Hash32
	want string // base64, "" if the answer gave none
	done bool
}

func newGetBody(resp *http.Response, w *watchdog, name string) *getBody {
	b := &getBody{resp: resp, w: w, name: name, crc: crc32.New(castagnoli)}
	for _, h := range resp.Header.Values("X-Goog-Hash") {
		for _, part := range strings.Split(h, ",") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(part), "crc32c="); ok {
				b.want = v
			}
		}
	}
	return b
}

func (b *getBody) Read(p []byte) (int, error) {
	if b.done {
		return 0, io.EOF
	}
	b.w.arm()
	n, err := b.resp.Body.Read(p)
	b.w.disarm()
	b.crc.Write(p[:n])
	if err == io.EOF {
		switch {
		case b.want == "":
			return n, fmt.Errorf("gcs get %s: the answer has no CRC32C to check the bytes against", b.name)
		case crcString(b.crc.Sum32()) != b.want:
			return n, fmt.Errorf("gcs get %s: the bytes don't match their CRC32C", b.name)
		}
		b.done = true
	} else if err != nil {
		err = fmt.Errorf("gcs get %s: %w", b.name, err)
	}
	return n, err
}

func (b *getBody) Close() error {
	err := b.resp.Body.Close()
	b.w.stop()
	return err
}

// list returns the object names starting with p, following every page.
// max > 0 stops after that many.
func (g *GCS) list(ctx context.Context, p string, max int) ([]string, error) {
	var out []string
	token := ""
	for {
		q := url.Values{"prefix": {p}, "fields": {"items(name),nextPageToken"}}
		if token != "" {
			q.Set("pageToken", token)
		}
		if max > 0 {
			q.Set("maxResults", fmt.Sprint(max))
		}
		u := g.endpoint + "/storage/v1/b/" + url.PathEscape(g.bucket) + "/o?" + q.Encode()
		var page struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := g.getJSON(ctx, "list", u, &page); err != nil {
			return nil, err
		}
		for _, it := range page.Items {
			out = append(out, it.Name)
		}
		if page.NextPageToken == "" || max > 0 && len(out) >= max {
			return out, nil
		}
		token = page.NextPageToken
	}
}

// getJSON GETs u into v, retrying.
func (g *GCS) getJSON(ctx context.Context, op, u string, v any) error {
	rt := retrier{p: g.retry}
	var last error
	for {
		resp, cancel, err := g.attempt(ctx, g.retry.Attempt, func(actx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(actx, http.MethodGet, u, nil)
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !transientErr(err) {
				return fmt.Errorf("gcs %s: %w", op, err)
			}
			last = err
		} else {
			switch {
			case resp.StatusCode == http.StatusOK:
				data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
				resp.Body.Close()
				cancel()
				if err == nil {
					err = json.Unmarshal(data, v)
					if err == nil {
						return nil
					}
				}
				last = fmt.Errorf("gcs %s: %w", op, err)
				if ctx.Err() != nil {
					return ctx.Err()
				}
			case retryableStatus(resp.StatusCode):
				last = answerError(op, "", resp)
				cancel()
			default:
				gerr := answerError(op, "", resp)
				cancel()
				return gerr
			}
		}
		more, err := rt.next(ctx)
		if err != nil {
			return err
		}
		if !more {
			return fmt.Errorf("gcs %s: giving up after %d attempts: %w", op, rt.n, last)
		}
	}
}

// List implements Remote.
func (g *GCS) List(ctx context.Context, prefix string) ([]string, error) {
	if err := checkPrefix(prefix); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	names, err := g.list(ctx, g.root()+prefix, 0)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, n := range names {
		key, ok := strings.CutPrefix(n, g.root())
		if !ok || CheckKey(key) != nil || !under(key, prefix) {
			continue
		}
		out = append(out, key)
	}
	slices.Sort(out)
	return out, nil
}

// Occupied reports whether any object, a key or not, is under the
// remote's prefix (in the whole bucket without one).
func (g *GCS) Occupied(ctx context.Context) (bool, error) {
	names, err := g.list(ctx, g.root(), 1)
	return len(names) > 0, err
}

// Delete implements Remote: DELETE on the object, retried as a read is.
// A 404, also after an attempt whose answer was lost, means it is gone.
func (g *GCS) Delete(ctx context.Context, key string) error {
	name, err := g.name(key)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	u := g.objectURL(name, url.Values{})
	rt := retrier{p: g.retry}
	var last error
	for {
		resp, cancel, err := g.attempt(ctx, g.retry.Attempt, func(actx context.Context) (*http.Request, error) {
			return http.NewRequestWithContext(actx, http.MethodDelete, u, nil)
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !transientErr(err) {
				return fmt.Errorf("gcs delete %s: %w", name, err)
			}
			last = err
		} else {
			switch {
			case resp.StatusCode/100 == 2, resp.StatusCode == http.StatusNotFound:
				drain(resp)
				cancel()
				return nil
			case retryableStatus(resp.StatusCode):
				last = answerError("delete", name, resp)
				cancel()
			default:
				gerr := answerError("delete", name, resp)
				cancel()
				return gerr
			}
		}
		more, err := rt.next(ctx)
		if err != nil {
			return err
		}
		if !more {
			return fmt.Errorf("gcs delete %s: giving up after %d attempts: %w", name, rt.n, last)
		}
	}
}
