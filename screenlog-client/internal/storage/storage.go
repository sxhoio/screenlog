package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"screenlog-client/internal/config"
	"screenlog-client/internal/contracts"
	"screenlog-client/internal/crypto"
)

// Backend abstracts local disk, S3/R2/MinIO, Google Drive v3, and relay uploads.
// All remote backends receive pre-encrypted SLG1 payloads by default.
type Backend interface {
	Name() string
	PutSegment(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string) (remoteKey string, err error)
	DeleteSegment(ctx context.Context, remoteKey string) error
	HealthCheck(ctx context.Context) error
}

// Verifier is optionally implemented by backends that verify uploaded object
// integrity (byte size and SHA-256 checksum/metadata) after upload.
type Verifier interface {
	VerifySegment(ctx context.Context, remoteKey string, manifest contracts.SegmentManifest) error
}

// ResumeHooks lets the upload queue persist resumable session URIs or
// multipart upload state so interrupted uploads resume after restart.
type ResumeHooks struct {
	SessionURI     string
	SaveSessionURI func(uri string) error
}

// ResumableBackend is optionally implemented by backends supporting resumable
// or multipart uploads with persistent session state.
type ResumableBackend interface {
	PutSegmentResumable(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string, hooks ResumeHooks) (remoteKey string, err error)
}

// RetentionPolicy defines automatic expiration and disk-cap pruning.
// Oldest segments are always deleted first when either limit is exceeded.
type RetentionPolicy struct {
	MaxAge       time.Duration
	MaxDiskBytes int64
}

var (
	// ErrAuthRequired indicates missing, expired, or rejected credentials/OAuth tokens.
	ErrAuthRequired = errors.New("storage authorization required")
	// ErrIntegrityFailed indicates a checksum or byte-length mismatch.
	ErrIntegrityFailed = errors.New("storage integrity verification failed")
	// ErrPermanent indicates a non-retryable failure (e.g., invalid config or missing source).
	ErrPermanent = errors.New("permanent storage error")
)

// HTTPError captures HTTP status codes returned by remote storage backends.
type HTTPError struct {
	Backend string
	Op      string
	Status  int
	Body    string
}

func (e *HTTPError) Error() string {
	body := strings.TrimSpace(e.Body)
	if len(body) > 256 {
		body = body[:256] + "..."
	}
	if body != "" {
		return fmt.Sprintf("%s %s failed: HTTP %d: %s", e.Backend, e.Op, e.Status, body)
	}
	return fmt.Sprintf("%s %s failed: HTTP %d", e.Backend, e.Op, e.Status)
}

// Unwrap classifies 401/403 as ErrAuthRequired for queue pause handling.
func (e *HTTPError) Unwrap() error {
	if e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden {
		return ErrAuthRequired
	}
	return nil
}

// HTTPStatus extracts an HTTP status code from err, or 0 if not an HTTPError.
func HTTPStatus(err error) int {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status
	}
	return 0
}

// IsAuthError reports whether err represents missing or rejected authorization.
func IsAuthError(err error) bool {
	if errors.Is(err, ErrAuthRequired) {
		return true
	}
	code := HTTPStatus(err)
	return code == http.StatusUnauthorized || code == http.StatusForbidden
}

// IsPermanentError reports whether err should not be retried automatically.
func IsPermanentError(err error) bool {
	return errors.Is(err, ErrPermanent)
}

// DefaultPrefix is the standard cloud object key prefix from ARCHITECTURE.md.
const DefaultPrefix = "screenlog/v1"

// ObjectKey builds the canonical segment object path:
// <prefix>/<device_id>/YYYY/MM/DD/<segment_id>.mp4.slg (UTC).
func ObjectKey(prefix string, manifest contracts.SegmentManifest) string {
	p := strings.Trim(strings.TrimSpace(prefix), "/")
	if p == "" {
		p = DefaultPrefix
	}
	device := sanitizePathPart(manifest.DeviceID)
	if device == "" {
		device = "unknown-device"
	}
	segID := sanitizePathPart(manifest.SegmentID)
	utc := manifest.StartTime.UTC()
	return path.Join(
		p,
		device,
		fmt.Sprintf("%04d", utc.Year()),
		fmt.Sprintf("%02d", int(utc.Month())),
		fmt.Sprintf("%02d", utc.Day()),
		segID+".mp4.slg",
	)
}

// ManifestObjectKey derives the companion manifest key for a segment object key.
func ManifestObjectKey(segmentKey string) string {
	if strings.HasSuffix(segmentKey, ".mp4.slg") {
		return strings.TrimSuffix(segmentKey, ".mp4.slg") + ".manifest.json"
	}
	return segmentKey + ".manifest.json"
}

// MarshalManifest serializes only non-sensitive segment metadata (never OCR text).
func MarshalManifest(manifest contracts.SegmentManifest) ([]byte, error) {
	if manifest.SchemaVersion == 0 {
		manifest.SchemaVersion = 1
	}
	if manifest.EncryptionMode == "" {
		manifest.EncryptionMode = "e2ee"
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// VerifyCipherFile verifies that cipherPath exists, starts with an SLG1 header,
// and matches expected size and SHA-256 (when non-zero / non-empty).
func VerifyCipherFile(cipherPath string, expectedBytes int64, expectedSHA256 string) (int64, string, error) {
	if err := crypto.VerifySLGHeader(cipherPath); err != nil {
		return 0, "", fmt.Errorf("%w: %v", ErrIntegrityFailed, err)
	}
	size, sum, err := crypto.FileSizeAndSHA256(cipherPath)
	if err != nil {
		return 0, "", err
	}
	if expectedBytes > 0 && size != expectedBytes {
		return size, sum, fmt.Errorf("%w: cipher size mismatch: got %d, want %d", ErrIntegrityFailed, size, expectedBytes)
	}
	if expectedSHA256 != "" && !strings.EqualFold(sum, expectedSHA256) {
		return size, sum, fmt.Errorf("%w: cipher sha256 mismatch: got %s, want %s", ErrIntegrityFailed, sum, expectedSHA256)
	}
	return size, sum, nil
}

// PrepareEncryptedSegment ensures a segment file is SLG1-encrypted before any
// upload. If srcPath already has a valid SLG1 header, it is reused (isTemp=false).
// Otherwise it is encrypted into stagingDir as <segment_id>.mp4.slg (isTemp=true).
// Remote uploads MUST fail closed when masterKey is missing for plaintext files.
func PrepareEncryptedSegment(masterKey []byte, keyID string, srcPath string, manifest contracts.SegmentManifest, stagingDir string) (cipherPath string, isTemp bool, outManifest contracts.SegmentManifest, err error) {
	outManifest = manifest
	if outManifest.SchemaVersion == 0 {
		outManifest.SchemaVersion = 1
	}
	if outManifest.EncryptionMode == "" {
		outManifest.EncryptionMode = "e2ee"
	}

	if crypto.VerifySLGHeader(srcPath) == nil {
		size, sum, hashErr := crypto.FileSizeAndSHA256(srcPath)
		if hashErr != nil {
			return "", false, outManifest, hashErr
		}
		if outManifest.CipherBytes > 0 && outManifest.CipherBytes != size {
			return "", false, outManifest, fmt.Errorf("%w: local cipher size mismatch: got %d, want %d", ErrIntegrityFailed, size, outManifest.CipherBytes)
		}
		if outManifest.SHA256Cipher != "" && !strings.EqualFold(outManifest.SHA256Cipher, sum) {
			return "", false, outManifest, fmt.Errorf("%w: local cipher sha256 mismatch: got %s, want %s", ErrIntegrityFailed, sum, outManifest.SHA256Cipher)
		}
		outManifest.CipherBytes = size
		outManifest.SHA256Cipher = sum
		if outManifest.KeyID == "" {
			if keyID != "" {
				outManifest.KeyID = keyID
			} else if len(masterKey) == crypto.KeySize {
				outManifest.KeyID = crypto.KeyFingerprint(masterKey)
			}
		}
		return srcPath, false, outManifest, nil
	}

	// Source is plaintext; require master key (fail closed).
	if len(masterKey) != crypto.KeySize {
		return "", false, outManifest, fmt.Errorf("%w: client encryption requires a %d-byte master key (set SCREENLOG_MASTER_KEY)", ErrPermanent, crypto.KeySize)
	}
	dek, err := crypto.DeriveDEK(masterKey, manifest.SegmentID)
	if err != nil {
		return "", false, outManifest, fmt.Errorf("%w: derive DEK: %v", ErrPermanent, err)
	}
	if stagingDir == "" {
		stagingDir = os.TempDir()
	}
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return "", false, outManifest, err
	}
	dst := filepath.Join(stagingDir, sanitizePathPart(manifest.SegmentID)+".mp4.slg")
	encRes, err := crypto.SealFile(dek, manifest.SegmentID, srcPath, dst)
	if err != nil {
		return "", false, outManifest, err
	}
	if outManifest.SHA256Plain != "" && !strings.EqualFold(outManifest.SHA256Plain, encRes.SHA256Plain) {
		_ = os.Remove(dst)
		return "", false, outManifest, fmt.Errorf("%w: source plain sha256 mismatch: got %s, want %s", ErrIntegrityFailed, encRes.SHA256Plain, outManifest.SHA256Plain)
	}
	outManifest.PlaintextBytes = encRes.PlainBytes
	outManifest.CipherBytes = encRes.CipherBytes
	outManifest.SHA256Plain = encRes.SHA256Plain
	outManifest.SHA256Cipher = encRes.SHA256Cipher
	if outManifest.KeyID == "" {
		if keyID != "" {
			outManifest.KeyID = keyID
		} else {
			outManifest.KeyID = crypto.KeyFingerprint(masterKey)
		}
	}
	return dst, true, outManifest, nil
}

// BuildBackendFromConfig constructs the configured storage backend without
// embedding any credentials in code or config files.
func BuildBackendFromConfig(cfg config.Config) (Backend, error) {
	switch cfg.StorageMode {
	case "", config.StorageLocal:
		root := strings.TrimSpace(cfg.LocalBackupDir)
		if root == "" {
			root = cfg.SegmentsDir()
		}
		return NewLocalBackend(LocalConfig{
			RootDir: root,
			Prefix:  DefaultPrefix,
		})
	case config.StorageS3:
		akEnv := defaultStr(cfg.S3.AccessKeyEnv, "AWS_ACCESS_KEY_ID")
		skEnv := defaultStr(cfg.S3.SecretKeyEnv, "AWS_SECRET_ACCESS_KEY")
		stEnv := defaultStr(cfg.S3.SessionTokenEnv, "AWS_SESSION_TOKEN")
		return NewS3Backend(S3Config{
			Endpoint:                cfg.S3.Endpoint,
			Region:                  cfg.S3.Region,
			Bucket:                  cfg.S3.Bucket,
			Prefix:                  cfg.S3.Prefix,
			PathStyle:               cfg.S3.PathStyle,
			AccessKeyID:             os.Getenv(akEnv),
			SecretAccessKey:         os.Getenv(skEnv),
			SessionToken:            os.Getenv(stEnv),
			MultipartThresholdBytes: cfg.S3.MultipartThresholdBytes,
			PartSizeBytes:           cfg.S3.PartSizeBytes,
		})
	case config.StorageGDrive:
		tokenFile := strings.TrimSpace(cfg.GDrive.TokenFile)
		if tokenFile == "" {
			tokenFile = filepath.Join(cfg.DataDir, "gdrive-token.json")
		}
		secret := ""
		if env := strings.TrimSpace(cfg.GDrive.ClientSecretEnv); env != "" {
			secret = os.Getenv(env)
		}
		return NewGDriveBackend(GDriveConfig{
			ClientID:     cfg.GDrive.ClientID,
			ClientSecret: secret,
			FolderID:     cfg.GDrive.FolderID,
			TokenFile:    tokenFile,
		})
	case config.StorageRelay:
		tokenEnv := defaultStr(cfg.ServerTokenEnv, "SCREENLOG_SERVER_TOKEN")
		return NewRelayBackend(RelayConfig{
			ServerURL:     cfg.ServerURL,
			Token:         os.Getenv(tokenEnv),
			PartSizeBytes: cfg.ServerPartSizeBytes,
		})
	default:
		return nil, fmt.Errorf("%w: unsupported storage mode %q", ErrPermanent, cfg.StorageMode)
	}
}

func sanitizePathPart(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\\", "_")
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "..", "_")
	return s
}

func defaultStr(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return strings.TrimSpace(v)
}
