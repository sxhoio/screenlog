package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"screenlog-client/internal/contracts"
)

// LocalConfig configures the local directory storage backend.
type LocalConfig struct {
	RootDir string
	Prefix  string
}

// LocalBackend stores encrypted SLG1 segments and companion manifests inside a
// local directory (e.g., an external drive, NAS mount, or backup folder).
type LocalBackend struct {
	rootDir string
	prefix  string
}

// NewLocalBackend creates a LocalBackend rooted at cfg.RootDir.
func NewLocalBackend(cfg LocalConfig) (*LocalBackend, error) {
	root := strings.TrimSpace(cfg.RootDir)
	if root == "" {
		return nil, fmt.Errorf("%w: local storage root_dir is required", ErrPermanent)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	prefix := strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	if prefix == "" {
		prefix = DefaultPrefix
	}
	return &LocalBackend{rootDir: abs, prefix: prefix}, nil
}

func (b *LocalBackend) Name() string { return "local" }

// RootDir returns the absolute root directory.
func (b *LocalBackend) RootDir() string { return b.rootDir }

// PutSegment copies cipherPath and writes the companion manifest atomically,
// verifying SHA-256 and byte length after writing.
func (b *LocalBackend) PutSegment(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	size, sum, err := VerifyCipherFile(cipherPath, manifest.CipherBytes, manifest.SHA256Cipher)
	if err != nil {
		return "", err
	}
	manifest.CipherBytes = size
	manifest.SHA256Cipher = sum

	key := ObjectKey(b.prefix, manifest)
	manifest.StorageKey = key
	dstPath, err := b.resolveKey(key)
	if err != nil {
		return "", err
	}
	manifestPath, err := b.resolveKey(ManifestObjectKey(key))
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return "", err
	}
	if err := copyFileAtomicVerified(ctx, cipherPath, dstPath, sum); err != nil {
		return "", err
	}
	manifestBytes, err := MarshalManifest(manifest)
	if err != nil {
		return "", err
	}
	if err := writeFileAtomic(manifestPath, manifestBytes); err != nil {
		return "", err
	}
	return key, nil
}

// VerifySegment checks that both the segment file and manifest exist locally
// and match the expected size and SHA-256 digest.
func (b *LocalBackend) VerifySegment(ctx context.Context, remoteKey string, manifest contracts.SegmentManifest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dstPath, err := b.resolveKey(remoteKey)
	if err != nil {
		return err
	}
	if _, _, err := VerifyCipherFile(dstPath, manifest.CipherBytes, manifest.SHA256Cipher); err != nil {
		return err
	}
	manifestPath, err := b.resolveKey(ManifestObjectKey(remoteKey))
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("%w: manifest missing: %v", ErrIntegrityFailed, err)
	}
	var saved contracts.SegmentManifest
	if err := json.Unmarshal(raw, &saved); err != nil {
		return fmt.Errorf("%w: corrupt manifest: %v", ErrIntegrityFailed, err)
	}
	if manifest.SHA256Cipher != "" && !strings.EqualFold(saved.SHA256Cipher, manifest.SHA256Cipher) {
		return fmt.Errorf("%w: manifest sha256 mismatch", ErrIntegrityFailed)
	}
	return nil
}

// DeleteSegment removes the segment file and its companion manifest (idempotent).
func (b *LocalBackend) DeleteSegment(ctx context.Context, remoteKey string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dstPath, err := b.resolveKey(remoteKey)
	if err != nil {
		return err
	}
	manifestPath, err := b.resolveKey(ManifestObjectKey(remoteKey))
	if err != nil {
		return err
	}
	for _, p := range []string{dstPath, manifestPath} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// HealthCheck verifies the root directory exists (or can be created) and is writable.
func (b *LocalBackend) HealthCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(b.rootDir, 0o700); err != nil {
		return err
	}
	probe, err := os.CreateTemp(b.rootDir, ".screenlog-health-*")
	if err != nil {
		return err
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return nil
}

func (b *LocalBackend) resolveKey(key string) (string, error) {
	cleaned := filepath.Clean(filepath.FromSlash(strings.TrimPrefix(key, "/")))
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "..") {
		return "", fmt.Errorf("%w: invalid local storage key %q", ErrPermanent, key)
	}
	full := filepath.Join(b.rootDir, cleaned)
	rel, err := filepath.Rel(b.rootDir, full)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("%w: path escapes root directory: %q", ErrPermanent, key)
	}
	return full, nil
}

func copyFileAtomicVerified(ctx context.Context, src, dst, wantSHA string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	buf := make([]byte, 256*1024)
	for {
		if err := ctx.Err(); err != nil {
			_ = out.Close()
			_ = os.Remove(tmp)
			return err
		}
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				_ = out.Close()
				_ = os.Remove(tmp)
				return werr
			}
			_, _ = h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = out.Close()
			_ = os.Remove(tmp)
			return rerr
		}
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: copied file sha256 mismatch: got %s, want %s", ErrIntegrityFailed, gotSHA, wantSHA)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func writeFileAtomic(dst string, data []byte) error {
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
