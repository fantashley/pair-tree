package remote

import "context"

// DeleteGCSObject removes an object from a GCS remote, for tests that
// clean up after themselves (the remote itself never deletes).
func DeleteGCSObject(ctx context.Context, g *GCS, key string) error {
	return g.deleteObject(ctx, key)
}
