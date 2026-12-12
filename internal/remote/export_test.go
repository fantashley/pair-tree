package remote

import (
	"context"
	"net/http"
)

// DeleteGCSObject removes an object from a GCS remote, for tests that
// clean up after themselves (the remote itself never deletes).
func DeleteGCSObject(ctx context.Context, g *GCS, key string) error {
	return g.Delete(ctx, key)
}

// WrapGCSTransport makes OpenGCS wrap the client's transport with wrap,
// so a test can inject faults against a real bucket.
func WrapGCSTransport(o *GCSOptions, wrap func(http.RoundTripper) http.RoundTripper) {
	o.wrap = wrap
}

// SetGCSBase makes OpenGCS send requests through base, under its token
// transport, so a test can reach a TLS fake with real credentials.
func SetGCSBase(o *GCSOptions, base http.RoundTripper) {
	o.Transport = base
}

// GCSDo sends req through the remote's own client (its token transport
// and redirect policy).
func GCSDo(g *GCS, req *http.Request) (*http.Response, error) {
	return g.client.Do(req)
}
