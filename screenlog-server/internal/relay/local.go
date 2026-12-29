package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"screenlog-server/internal/contracts"
)

// LocalForwarder relays opaque ciphertext segments and companion manifests to
// a local directory (for example, a mounted NAS or external disk).
type LocalForwarder struct {
	rootDir string
	prefix  string
}

// NewLocalForwarder creates a LocalForwarder targeting rootDir.
func NewLocalForwarder(rootDir, prefix string) (*LocalForwarder, error) {
	root := strings.TrimSpace(rootDir)
	if root == "" {
		return nil, errors.New("local relay requires root directory")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	if strings.TrimSpace(prefix) == "" {
		prefix = DefaultPrefix
	}
	return &LocalForwarder{rootDir: root, prefix: prefix}, nil
}

func (f *LocalForwarder) Name() string { return "local" }

// Forward copies cipherPath atomically to rootDir/<ObjectKey> and verifies SHA-256.
func (f *LocalForwarder) Forward(_ context.Context, manifest contracts.SegmentManifest, cipherPath string) (string, error) {
	key := ObjectKey(f.prefix, manifest)
	dst := filepath.Join(f.rootDir, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	src, err := os.Open(cipherPath)
	if err != nil {
		return "", err
	}
	defer src.Close()

	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), src)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return "", copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return "", closeErr
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if manifest.SHA256Cipher != "" && !strings.EqualFold(gotSHA, manifest.SHA256Cipher) {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("local relay sha256 mismatch: got %s, want %s", gotSHA, manifest.SHA256Cipher)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}

	manifest.CipherBytes = n
	manifest.SHA256Cipher = gotSHA
	manifest.StorageKey = key
	if mBytes, err := marshalManifest(manifest); err == nil {
		mDst := filepath.Join(f.rootDir, filepath.FromSlash(ManifestObjectKey(key)))
		_ = os.WriteFile(mDst, mBytes, 0o600)
	}
	return key, nil
}
