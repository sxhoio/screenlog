package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"screenlog-client/internal/contracts"
	"screenlog-client/internal/crypto"
)

func makeTestSegment(t *testing.T, dir, segID string, plain []byte) (masterKey []byte, slgPath string, manifest contracts.SegmentManifest) {
	t.Helper()
	masterKey = make([]byte, crypto.KeySize)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatal(err)
	}
	plainPath := filepath.Join(dir, segID+".mp4")
	if err := os.WriteFile(plainPath, plain, 0o600); err != nil {
		t.Fatal(err)
	}
	slgPath = filepath.Join(dir, segID+".mp4.slg")
	dek, err := crypto.DeriveDEK(masterKey, segID)
	if err != nil {
		t.Fatal(err)
	}
	res, err := crypto.SealFile(dek, segID, plainPath, slgPath)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	manifest = contracts.SegmentManifest{
		SchemaVersion:  1,
		SegmentID:      segID,
		DeviceID:       "dev-test-mac",
		DisplayID:      1,
		StartTime:      start,
		EndTime:        start.Add(5 * time.Minute),
		Codec:          "hevc_hvc1",
		FrameCount:     30,
		Width:          1920,
		Height:         1080,
		PlaintextBytes: res.PlainBytes,
		CipherBytes:    res.CipherBytes,
		SHA256Plain:    res.SHA256Plain,
		SHA256Cipher:   res.SHA256Cipher,
		EncryptionMode: "e2ee",
		KeyID:          crypto.KeyFingerprint(masterKey),
	}
	return masterKey, slgPath, manifest
}

func TestLocalBackendPutVerifyDelete(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	rootDir := t.TempDir()

	plain := bytes.Repeat([]byte("LOCAL-SECRET-MP4-FRAME"), 256)
	_, slgPath, manifest := makeTestSegment(t, srcDir, "seg-local-1", plain)

	b, err := NewLocalBackend(LocalConfig{RootDir: rootDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}

	key, err := b.PutSegment(ctx, manifest, slgPath)
	if err != nil {
		t.Fatalf("PutSegment: %v", err)
	}
	if !strings.HasPrefix(key, "screenlog/v1/dev-test-mac/2026/12/29/seg-local-1.mp4.slg") {
		t.Fatalf("unexpected key: %s", key)
	}
	if err := b.VerifySegment(ctx, key, manifest); err != nil {
		t.Fatalf("VerifySegment: %v", err)
	}

	// Stored payload must remain encrypted and not contain plaintext marker.
	storedBytes, err := os.ReadFile(filepath.Join(rootDir, filepath.FromSlash(key)))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(storedBytes, []byte("LOCAL-SECRET-MP4-FRAME")) {
		t.Fatal("stored payload leaked plaintext")
	}

	// Tampering stored file must fail VerifySegment.
	storedPath := filepath.Join(rootDir, filepath.FromSlash(key))
	storedBytes[len(storedBytes)-1] ^= 0x01
	_ = os.WriteFile(storedPath, storedBytes, 0o600)
	if err := b.VerifySegment(ctx, key, manifest); !errors.Is(err, ErrIntegrityFailed) {
		t.Fatalf("expected ErrIntegrityFailed after tamper, got %v", err)
	}

	// Path traversal must be rejected.
	if err := b.DeleteSegment(ctx, "../../etc/passwd"); !errors.Is(err, ErrPermanent) {
		t.Fatalf("expected ErrPermanent for path traversal, got %v", err)
	}

	if err := b.DeleteSegment(ctx, key); err != nil {
		t.Fatalf("DeleteSegment: %v", err)
	}
	// Idempotent delete.
	if err := b.DeleteSegment(ctx, key); err != nil {
		t.Fatalf("second DeleteSegment: %v", err)
	}
	if _, err := os.Stat(storedPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected segment file deleted")
	}
	manifestPath := filepath.Join(rootDir, filepath.FromSlash(ManifestObjectKey(key)))
	if _, err := os.Stat(manifestPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected manifest file deleted")
	}
}
