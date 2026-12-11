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
