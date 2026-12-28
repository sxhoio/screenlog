package relay

import (
	"context"

	"screenlog-server/internal/contracts"
)

// Forwarder relays opaque encrypted SLG1 segments from the server's staging
// area to user-configured S3/R2/MinIO or Google Drive storage.
type Forwarder interface {
	Name() string
	Forward(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string) (remoteKey string, err error)
}
