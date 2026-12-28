package storage

import (
	"context"
	"time"

	"screenlog-client/internal/contracts"
)

// Backend abstracts local disk, S3/R2/MinIO, Google Drive v3, and relay uploads.
// All remote backends receive pre-encrypted SLG1 payloads by default.
type Backend interface {
	Name() string
	PutSegment(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string) (remoteKey string, err error)
	DeleteSegment(ctx context.Context, remoteKey string) error
	HealthCheck(ctx context.Context) error
}

// RetentionPolicy defines automatic expiration and disk-cap pruning.
// Oldest segments are always deleted first when either limit is exceeded.
type RetentionPolicy struct {
	MaxAge       time.Duration
	MaxDiskBytes int64
}
