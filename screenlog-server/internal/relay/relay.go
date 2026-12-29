package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"

	"screenlog-server/internal/config"
	"screenlog-server/internal/contracts"
)

// DefaultPrefix is the canonical cloud object prefix matching screenlog-client.
const DefaultPrefix = "screenlog/v1"

// ErrAuthRequired indicates missing, expired, or rejected backend credentials.
var ErrAuthRequired = errors.New("relay authorization required")

// HTTPError captures HTTP status codes from remote relay destinations.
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

func (e *HTTPError) Unwrap() error {
	if e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden {
		return ErrAuthRequired
	}
	return nil
}

// IsAuthError reports whether err represents rejected/missing credentials.
func IsAuthError(err error) bool {
	return errors.Is(err, ErrAuthRequired)
}

// Forwarder relays opaque encrypted SLG1 segments from the server's staging
// area to user-configured local directory, S3/R2/MinIO, or Google Drive storage.
type Forwarder interface {
	Name() string
	Forward(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string) (remoteKey string, err error)
}

// NoneForwarder keeps committed ciphertext segments staged on the server only.
type NoneForwarder struct{}

func (NoneForwarder) Name() string { return "none" }
func (NoneForwarder) Forward(context.Context, contracts.SegmentManifest, string) (string, error) {
	return "", nil
}

// ObjectKey builds <prefix>/<device_id>/YYYY/MM/DD/<segment_id>.mp4.slg.
func ObjectKey(prefix string, manifest contracts.SegmentManifest) string {
	p := strings.Trim(strings.TrimSpace(prefix), "/")
	if p == "" {
		p = DefaultPrefix
	}
	dev := sanitizePathPart(manifest.DeviceID)
	if dev == "" {
		dev = "unknown-device"
	}
	seg := sanitizePathPart(manifest.SegmentID)
	utc := manifest.StartTime.UTC()
	return path.Join(
		p,
		dev,
		fmt.Sprintf("%04d", utc.Year()),
		fmt.Sprintf("%02d", int(utc.Month())),
		fmt.Sprintf("%02d", utc.Day()),
		seg+".mp4.slg",
	)
}

// ManifestObjectKey derives the companion metadata manifest path.
func ManifestObjectKey(segmentKey string) string {
	if strings.HasSuffix(segmentKey, ".mp4.slg") {
		return strings.TrimSuffix(segmentKey, ".mp4.slg") + ".manifest.json"
	}
	return segmentKey + ".manifest.json"
}

func marshalManifest(manifest contracts.SegmentManifest) ([]byte, error) {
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

func fileSizeAndSHA256(p string) (int64, string, error) {
	f, err := os.Open(p)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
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

// BuildForwarder constructs the configured relay destination without bundled secrets.
func BuildForwarder(cfg config.Config) (Forwarder, error) {
	switch strings.TrimSpace(cfg.RelayMode) {
	case "", "none":
		return NoneForwarder{}, nil
	case "local":
		return NewLocalForwarder(cfg.LocalRelayDir, DefaultPrefix)
	case "s3":
		akEnv := defaultStr(cfg.S3.AccessKeyEnv, "AWS_ACCESS_KEY_ID")
		skEnv := defaultStr(cfg.S3.SecretKeyEnv, "AWS_SECRET_ACCESS_KEY")
		stEnv := defaultStr(cfg.S3.SessionTokenEnv, "AWS_SESSION_TOKEN")
		return NewS3Forwarder(S3Config{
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
	case "gdrive":
		tokFile := strings.TrimSpace(cfg.GDrive.TokenFile)
		if tokFile == "" {
			tokFile = path.Join(cfg.DataDir, "gdrive-token.json")
		}
		secret := ""
		if env := strings.TrimSpace(cfg.GDrive.ClientSecretEnv); env != "" {
			secret = os.Getenv(env)
		}
		return NewGDriveForwarder(GDriveConfig{
			ClientID:     cfg.GDrive.ClientID,
			ClientSecret: secret,
			FolderID:     cfg.GDrive.FolderID,
			TokenFile:    tokFile,
		})
	default:
		return nil, fmt.Errorf("unsupported relay_mode %q", cfg.RelayMode)
	}
}
